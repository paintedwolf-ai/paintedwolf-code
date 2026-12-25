package resultrelations_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultlanding"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/resultrelations"
	"github.com/lycaon/lycaon/internal/session"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

const coordinator = "coord"

type projects struct{ project *project.Project }

func (p projects) Get(context.Context, string) (*project.Project, error) { return p.project, nil }

// host runs real workers over a project of two plain folders, neither a Git
// repository, through the claim, completion, preview and promotion paths.
type host struct {
	db        *db.Store
	services  worker.SQLServices
	records   *workerrecords.Store
	decisions workerops.Decisions
	merge     *resultlanding.MergeService
	promotion *promotionstate.Service
	// republished hears that a chat's results were judged for its board.
	republished chan struct{}
	source      resultrelations.Sources
	roots       map[string]string
	// worker is the worker each job belongs to.
	worker map[string]string
	rounds int
	edits  int
}

// hired is a worker with the latest job it ran.
type hired struct {
	id, session string
	task        *api.WorkerTask
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{db: testdbfixture.Open(t, "store.db"), roots: map[string]string{}, worker: map[string]string{}}
	p := &project.Project{ID: testdbseed.DefaultProjectID}
	for i, id := range []string{"root-a", "root-b"} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve root", err)
		for name, body := range map[string]string{"main.go": "package main\n", "old/moved.go": "package moved\n", "gone.go": "package gone\n"} {
			write(t, filepath.Join(dir, name), body)
		}
		testdbseed.InsertProjectRootWithID(t, h.db, p.ID, id, dir)
		p.Roots = append(p.Roots, project.Root{ID: id, ProjectID: p.ID, Path: dir, Label: id, IsPrimary: i == 0, Kind: project.RootKindAttached})
		h.roots[id] = dir
	}
	testdbseed.InsertSession(t, h.db, coordinator, p.ID)
	store := projects{p}
	data := testbaseline.DataDir(t, h.db)
	manager := workspace.NewManager(filepath.Join(data, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	checkpoints, err := manager.CheckpointCoordinator()
	testutil.FailErr(t, "open checkpoints", err)
	manager.WithRecovery(checkpoints)
	h.services = worker.NewSQLServices(h.db, 16)
	h.records = workerrecords.New(h.db)
	session.SetRoundCheckpoints(func(jobID string) (string, bool) {
		round, ok, err := h.records.RoundByJob(context.Background(), jobID)
		return round.CheckpointID, err == nil && ok && round.SettledAt != ""
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	lanes := &worker.WorkerLanes{
		Lanes: workerlane.New(manager, h.records), Records: h.records, State: workerlane.NewM14State(h.services.Tasks), Checkpoints: checkpoints,
	}
	branches := h.services.Queue.Branches
	branches.SetProjectStore(store)
	branches.SetBaselineStore(sourceledger.New(h.db, filepath.Join(data, "source-content"), sourceledger.Timing{}).Baselines)
	branches.SetWorkerWorkspaceManager(manager)
	branches.SetWorkerLanes(lanes)
	h.decisions = sessiondecisions.NewSQL(h.db)
	promotion := promotionstate.New()
	h.promotion = promotion
	h.merge = &resultlanding.MergeService{
		Queue: h.services.Tasks, Branches: branches, Store: h.services.Promotions, DataDir: data,
		Workspace: manager, Projects: store, Lanes: lanes, Names: h.records, Sessions: h.services.Tasks,
	}
	roots := func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
		return worker.TaskRootRefs(ctx, task, store)
	}
	roster := workerroster.Source{Reader: workerops.Reader{Records: h.records, Jobs: h.services.Tasks, Decisions: h.decisions}}
	promotion.SetPlanSources(promotionstate.PlanSources{
		Tasks: func(ctx context.Context, sessionID string) ([]api.WorkerTask, error) {
			return h.services.Tasks.ListBySession(ctx, "", sessionID)
		},
		Results: roster.Results, Roots: roots, Lineage: branches.Lineage,
		Stored: session.StoredPaths,
	})
	promotion.SetLanding(h.merge)
	h.merge.Orders = promotion
	h.republished = make(chan struct{}, 1)
	promotion.SetRepublish(func(context.Context, string, string) {
		select {
		case h.republished <- struct{}{}:
		default:
		}
	})
	t.Cleanup(promotion.Close)
	h.source = resultrelations.Sources{
		Snapshot: func(ctx context.Context) (*sql.Tx, func(), error) {
			tx, err := h.db.BeginReadTx(ctx)
			if err != nil {
				return nil, nil, err
			}
			return tx, func() { _ = tx.Rollback() }, nil
		},
		Tasks: func(tx *sql.Tx) resultrelations.Tasks { return h.services.Tasks.In(tx) },
		Workers: func(tx *sql.Tx) workerops.Reader {
			return workerops.NewReader(workerrecords.New(db.InSnapshot(tx)), h.services.Tasks.In(tx), nil, nil, nil)
		},
		Lineage: branches.LineageTx,
		Roots: func(ctx context.Context, _ *sql.Tx, task *api.WorkerTask) []projectroot.RootRef {
			return roots(ctx, task)
		}, Promotion: promotion,
	}
	return h
}

// published is the board's plan once the host has looked, however often it is
// published until then.
func (h *host) published(t *testing.T, tasks []api.WorkerTask) *api.OverlayMergePlan {
	t.Helper()
	for {
		plan := h.promotion.PublishedMergePlan(t.Context(), coordinator, tasks)
		if plan == nil || !slices.ContainsFunc(plan.Entries, func(e api.OverlayMergePlanEntry) bool { return e.Merge == api.WorkerMergeOutlookPending }) {
			return plan
		}
		<-h.republished
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(body), 0o644))
}

func (h *host) actor() workerrecords.Actor {
	return workerrecords.Actor{SessionID: coordinator, Role: workerrecords.RoleCoordinator, PrincipalID: coordinator}
}

func (h *host) hire(t *testing.T, name string) *hired {
	t.Helper()
	w := &hired{session: "session-" + name}
	now := timelayout.Format(time.Now().UTC())
	_, err := h.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, 'implementer', ?, ?, ?, ?, NULL)`,
		w.session, testdbseed.DefaultProjectID, coordinator, now, now, now, coordinator)
	testutil.FailErr(t, "insert worker session", err)
	receipt, err := h.records.CreateWorker(t.Context(), h.actor(), workerrecords.Op{ID: "create-" + name},
		workerrecords.WorkerSpec{Name: name, AgentType: "implementer", ScopeMode: "write", ChildSessionID: w.session})
	testutil.FailErr(t, "create worker", err)
	w.id = receipt.WorkerID
	return w
}

// start claims the worker's next round, stacked on base when it is given. The
// coordinator has read the round before it.
func (h *host) start(t *testing.T, w *hired, base *hired) {
	t.Helper()
	if w.task != nil {
		testutil.FailErr(t, "deliver the last round", h.services.Queue.MarkOutcomeDelivered(t.Context(), w.task.ID))
	}
	h.rounds++
	job := fmt.Sprintf("job-%02d", h.rounds)
	scope := &api.TaskScope{Mode: api.TaskScopeModeWrite}
	if base != nil {
		scope.BaseOverlayID = base.task.ID
	}
	_, err := h.services.Queue.Enqueue(t.Context(), api.WorkerTask{
		ID: job, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: coordinator, ChildSessionID: w.session,
		WorkspacePath: h.roots["root-a"], WorkspaceRootID: "root-a", Scope: scope, AgentType: "implementer", Prompt: "change it", Brief: "change it",
	})
	testutil.FailErr(t, "enqueue", err)
	round := workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"}
	if w.task != nil {
		round.Instruction = "go on"
	}
	_, err = h.records.AdmitRound(t.Context(), h.actor(), workerrecords.Op{ID: "admit-" + job}, w.id, round)
	testutil.FailErr(t, "admit round", err)
	h.worker[job] = w.id
	claimed, err := h.services.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	if claimed == nil || claimed.ID != job {
		t.Fatalf("claimed %+v, want %s", claimed, job)
	}
	w.task, err = h.services.Queue.Branches.ClaimWorkerBranch(t.Context(), job)
	testutil.FailErr(t, "claim workspace", err)
	w.task.ClaimToken = claimed.ClaimToken
}

func (h *host) finish(t *testing.T, w *hired) {
	t.Helper()
	won, err := h.services.Queue.Complete(t.Context(), w.task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete: won=%v err=%v", won, err)
	}
	w.task, _ = h.services.Tasks.Get(w.task.ID)
}

// edit is where the worker's copy of a project file lives.
func (h *host) edit(t *testing.T, w *hired, root, rel string) string {
	t.Helper()
	refs, err := workspace.BranchRootRefs(w.task.WorkspaceRoot)
	testutil.FailErr(t, "locate worker roots", err)
	if at, ok := projectroot.RootRefByID(refs, root); ok {
		return filepath.Join(at.Path, rel)
	}
	t.Fatalf("worker has no root %s", root)
	return ""
}

func (h *host) handle(t *testing.T, w *hired) string {
	t.Helper()
	names, ok, err := h.records.NamesByJob(t.Context(), w.task.ID)
	if err != nil || !ok {
		t.Fatalf("name result: ok=%v err=%v", ok, err)
	}
	return names.Handle
}

func (h *host) readers(sessionID string) recordrelations.Readers {
	var readers recordrelations.Readers
	resultrelations.Bind(&readers, h.source, recordrelations.Topology{SessionID: sessionID, IsWorker: sessionID != coordinator})
	return readers
}

func listed[Row any](t *testing.T, read func(context.Context, recordrelations.Request) ([]Row, []recordrelations.Incomplete, error)) ([]Row, []recordrelations.Incomplete) {
	t.Helper()
	out, gaps, err := read(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read relation", err)
	return out, gaps
}

// rows reads a relation that lists everything.
func rows[Row any](t *testing.T, read func(context.Context, recordrelations.Request) ([]Row, []recordrelations.Incomplete, error)) []Row {
	t.Helper()
	out, gaps := listed(t, read)
	if len(gaps) != 0 {
		t.Fatalf("the relation misses %+v", gaps)
	}
	return out
}

func TestWorkspacesNameWhatTheyWerePreparedFrom(t *testing.T) {
	h := newHost(t)
	stage := func(name string, base *hired) *hired {
		w := h.hire(t, name)
		h.start(t, w, base)
		write(t, h.edit(t, w, "root-a", name+".go"), "package "+name+"\n")
		return w
	}
	a := stage("a", nil)
	copier := stage("copier", nil)
	write(t, h.edit(t, copier, "root-a", "a.go"), "package a\n")
	h.finish(t, a)
	h.finish(t, copier)
	b := stage("b", a)
	h.finish(t, b)
	c := stage("c", b)
	h.finish(t, c)

	included := func(w *hired) map[string]string {
		out := map[string]string{}
		for _, row := range rows(t, h.readers(coordinator).IncludedResults) {
			if strings.HasPrefix(row.WorkspaceId, w.id+".") {
				out[row.ResultRef] = row.How
			}
		}
		return out
	}
	want := func(when string, w *hired, expected map[string]string) {
		t.Helper()
		if got := included(w); !reflect.DeepEqual(got, expected) {
			t.Fatalf("%s: included = %v, want %v", when, got, expected)
		}
	}
	want("an unstacked worker", a, map[string]string{})
	want("a worker that wrote the same bytes", copier, map[string]string{})
	want("one step", b, map[string]string{h.handle(t, a): resultrelations.IncludedDirect})
	want("two steps", c, map[string]string{h.handle(t, b): resultrelations.IncludedDirect, h.handle(t, a): resultrelations.IncludedTransitive})

	landed, err := h.merge.PromoteOverlay(t.Context(), coordinator, a.task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote", err)
	if landed.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promotion left a %s", landed.Status)
	}
	want("started before a landing", copier, map[string]string{})
	d := stage("d", nil)
	want("started after a landing", d, map[string]string{h.handle(t, a): resultrelations.IncludedPromoted})
	if own, hidden := listed(t, h.readers(d.session).IncludedResults); len(own) != 0 || len(hidden) != 1 || hidden[0].Subject != "" || hidden[0].Count != 1 {
		t.Fatalf("a worker reads another's landed result as %+v, missing %+v", own, hidden)
	}
	if own := rows(t, h.readers(c.session).IncludedResults); len(own) != 2 {
		t.Fatalf("a stacked worker reads what it was built on as %+v", own)
	}
	want("already stacked when its base landed", c, map[string]string{h.handle(t, b): resultrelations.IncludedDirect, h.handle(t, a): resultrelations.IncludedTransitive})
	before := included(c)
	h.start(t, c, nil)
	want("another round", c, before)

	origins := map[string]recordrelations.WorkspaceOriginsRow{}
	for _, row := range rows(t, h.readers(coordinator).WorkspaceOrigins) {
		if other, taken := origins[row.OriginId]; taken {
			t.Fatalf("origins %+v and %+v share a key", other, row)
		}
		origins[row.OriginId] = row
	}
	kinds := map[string]int{}
	for _, row := range rows(t, h.readers(coordinator).Workspaces) {
		kinds[row.Kind]++
		if row.State != resultrelations.StateLive {
			t.Fatalf("workspace %+v is not live", row)
		}
		if row.Kind == resultrelations.KindProject {
			continue
		}
		origin, ok := origins[*row.OriginId]
		if !ok || origin.RootIds == nil || *origin.RootIds != `["root-a","root-b"]` {
			t.Fatalf("workspace %+v has origin %+v", row, origin)
		}
		if stacked := row.Kind == resultrelations.KindStacked; stacked != (origin.Kind == resultrelations.OriginResult) || stacked != (origin.ResultRef != nil) {
			t.Fatalf("workspace %+v disagrees with its origin %+v", row, origin)
		}
	}
	if !reflect.DeepEqual(kinds, map[string]int{resultrelations.KindProject: 1, resultrelations.KindWorker: 3, resultrelations.KindStacked: 2}) {
		t.Fatalf("workspace kinds = %v", kinds)
	}
	for _, w := range []*hired{a, b, c, d} {
		own := rows(t, h.readers(w.session).Workspaces)
		if len(own) != 1 || *own[0].TaskId != w.task.ID && w != c {
			t.Fatalf("a worker reads %+v", own)
		}
	}

	testutil.FailErr(t, "remove a workspace", os.RemoveAll(d.task.WorkspaceRoot))
	if row := rows(t, h.readers(d.session).Workspaces)[0]; row.State == resultrelations.StateLive {
		t.Fatalf("a removed workspace reads %+v", row)
	}
	testutil.FailErr(t, "remove a project folder", os.RemoveAll(h.roots["root-b"]))
	if row := rows(t, h.readers(coordinator).Workspaces)[0]; row.Kind != resultrelations.KindProject || row.State == resultrelations.StateLive {
		t.Fatalf("a project missing a folder reads %+v", row)
	}
}

// A workspace whose record is out of reach, and a project whose folders are,
// are not known. Neither reads as gone, live or started from the project.
func TestWhatCannotBeReachedIsNotKnown(t *testing.T) {
	h := newHost(t)
	base, child := h.hire(t, "base"), h.hire(t, "child")
	h.round(t, base, nil, h.finish)
	h.round(t, child, base, h.finish)
	type answer struct {
		kind, origin string
		included     int
		gaps         [3][]recordrelations.Incomplete
	}
	read := func() (out answer) {
		t.Helper()
		own := h.readers(child.session)
		spaces, missing := listed(t, own.Workspaces)
		origins, missingOrigins := listed(t, own.WorkspaceOrigins)
		included, missingResults := listed(t, own.IncludedResults)
		if len(spaces) != 1 || len(origins) != 1 {
			t.Fatalf("a worker reads %+v and %+v", spaces, origins)
		}
		return answer{spaces[0].Kind, origins[0].Kind, len(included), [3][]recordrelations.Incomplete{missing, missingOrigins, missingResults}}
	}
	known := read()
	if known.kind != resultrelations.KindStacked || known.origin != resultrelations.OriginResult || known.included != 1 || len(slices.Concat(known.gaps[:]...)) != 0 {
		t.Fatalf("a stacked worker reads %+v", known)
	}
	record := enginepaths.MetaDirForBranchRoot(child.task.WorkspaceRoot)
	unknown := func(why string) {
		t.Helper()
		lost := read()
		if lost.kind != resultrelations.Unknown || lost.origin != resultrelations.Unknown || lost.included != 0 {
			t.Errorf("a workspace %s reads %+v", why, lost)
		}
		for i, gaps := range lost.gaps {
			if len(gaps) != 1 {
				t.Errorf("relation %d of a workspace %s misses %+v", i, why, gaps)
			}
		}
	}
	lineage := h.source.Lineage
	h.source.Lineage = func(ctx context.Context, tx *sql.Tx, projectID, _ string) (*resultlineage.Lineage, error) {
		return lineage(ctx, tx, projectID, "another chat")
	}
	unknown("prepared from a checkpoint of no known result")
	h.source.Lineage = lineage
	testutil.FailErr(t, "put the record out of reach", os.Rename(record, record+".away"))
	unknown("out of reach")
	testutil.FailErr(t, "bring the record back", os.Rename(record+".away", record))
	if again := read(); !reflect.DeepEqual(again, known) {
		t.Errorf("a workspace that is back reads %+v, want %+v", again, known)
	}

	at := func(path string) []projectroot.RootRef {
		return []projectroot.RootRef{{ID: "root-a", Path: path, IsPrimary: true}}
	}
	for name, tc := range map[string]struct {
		roots []projectroot.RootRef
		state string
	}{
		"the project cannot be read": {nil, resultrelations.Unknown},
		"its volume is away":         {at(filepath.Join(t.TempDir(), "volume", "project")), resultrelations.Unknown},
		"its folder was removed":     {at(filepath.Join(t.TempDir(), "project")), string(workerworkspace.StateGone)},
		"its folder is there":        {at(t.TempDir()), resultrelations.StateLive},
	} {
		src := h.source
		src.Roots = func(context.Context, *sql.Tx, *api.WorkerTask) []projectroot.RootRef { return tc.roots }
		var readers recordrelations.Readers
		resultrelations.Bind(&readers, src, recordrelations.Topology{SessionID: coordinator})
		all, gaps := listed(t, readers.Workspaces)
		i := slices.IndexFunc(all, func(row recordrelations.WorkspacesRow) bool { return row.Kind == resultrelations.KindProject })
		if i < 0 || all[i].State != tc.state || (len(gaps) == 1) != (tc.state == resultrelations.Unknown) {
			t.Errorf("%s: the project reads %+v, missing %+v", name, all, gaps)
		}
	}
}

// Which results the project already held is in the database, whatever became of the record beside
// the workspace.
func TestALostOriginHidesOnlyWhatItSays(t *testing.T) {
	h := newHost(t)
	landed, base, child := h.hire(t, "landed"), h.hire(t, "base"), h.hire(t, "child")
	h.round(t, landed, nil, h.finish)
	testutil.FailErr(t, "land", h.land(t, h.handle(t, landed)))
	h.round(t, base, nil, h.finish)
	h.round(t, child, base, h.finish)
	included := func() (how map[string]string, missing []string) {
		t.Helper()
		how = map[string]string{}
		all, gaps := listed(t, h.readers(coordinator).IncludedResults)
		for _, row := range all {
			if strings.HasPrefix(row.WorkspaceId, child.id+".") {
				how[row.ResultRef] = row.How
			}
		}
		for _, gap := range gaps {
			missing = append(missing, strings.SplitN(gap.Subject, ".", 2)[0])
		}
		return how, missing
	}
	held := map[string]string{h.handle(t, landed): resultrelations.IncludedPromoted}
	whole := maps.Clone(held)
	whole[h.handle(t, base)] = resultrelations.IncludedDirect
	if how, missing := included(); !maps.Equal(how, whole) || len(missing) != 0 {
		t.Fatalf("included = %v, missing %v; want %v", how, missing, whole)
	}
	record := enginepaths.MetaDirForBranchRoot(child.task.WorkspaceRoot)
	testutil.FailErr(t, "put the record out of reach", os.Rename(record, record+".away"))
	if how, missing := included(); !maps.Equal(how, held) || !slices.Equal(missing, []string{child.id}) {
		t.Errorf("without its record: included = %v, missing %v; want %v and %s", how, missing, held, child.id)
	}
}

func TestOverlayRelationsKeepRootsApartAndNeverPreview(t *testing.T) {
	h := newHost(t)
	one, two, three := h.hire(t, "one"), h.hire(t, "two"), h.hire(t, "three")
	for _, w := range []*hired{one, two, three} {
		h.start(t, w, nil)
	}
	write(t, h.edit(t, one, "root-a", "main.go"), "package main // one\n")
	write(t, h.edit(t, one, "root-b", "main.go"), "package main // one\n")
	write(t, h.edit(t, one, "root-a", "added.go"), "package added\n")
	testutil.FailErr(t, "delete", os.Remove(h.edit(t, one, "root-a", "gone.go")))
	write(t, h.edit(t, one, "root-a", "new/moved.go"), "package moved\n")
	testutil.FailErr(t, "move", os.Remove(h.edit(t, one, "root-a", "old/moved.go")))
	write(t, h.edit(t, two, "root-a", "main.go"), "package main // two\n")
	write(t, h.edit(t, three, "root-b", "gone.go"), "package gone // three\n")
	write(t, h.edit(t, three, "root-a", "new/other.go"), "package other\n")

	h.finish(t, one)
	if shared := rows(t, h.readers(coordinator).OverlayOverlaps); len(shared) != 0 {
		t.Fatalf("a running worker's edits overlap: %+v", shared)
	}
	h.finish(t, two)
	h.finish(t, three)

	type change struct{ root, path, kind, from string }
	paths := map[string][]change{}
	for _, row := range rows(t, h.readers(coordinator).OverlayPaths) {
		from := ""
		if row.RenamedFrom != nil {
			from = *row.RenamedFrom
		}
		if row.Complete != 1 || !row.RowUntrusted {
			t.Fatalf("stored inventory reads %+v", row)
		}
		paths[row.WorkerId] = append(paths[row.WorkerId], change{row.RootId, row.Path, row.ChangeKind, from})
	}
	expected := map[string][]change{
		one.id: {
			{"root-a", "added.go", "added", ""}, {"root-a", "gone.go", "deleted", ""}, {"root-a", "main.go", "modified", ""},
			{"root-a", "new/moved.go", "renamed", "old/moved.go"}, {"root-a", "old/moved.go", "deleted", ""}, {"root-b", "main.go", "modified", ""},
		},
		two.id:   {{"root-a", "main.go", "modified", ""}},
		three.id: {{"root-a", "new/other.go", "added", ""}, {"root-b", "gone.go", "modified", ""}},
	}
	for id, changes := range paths {
		slices.SortFunc(changes, func(x, y change) int {
			if x.root+x.path < y.root+y.path {
				return -1
			}
			return 1
		})
		if !reflect.DeepEqual(changes, expected[id]) {
			t.Fatalf("worker %s changes %+v, want %+v", id, changes, expected[id])
		}
	}
	if len(paths) != len(expected) {
		t.Fatalf("overlay paths cover %d results", len(paths))
	}

	for session, count := range map[string]int{coordinator: 1, one.session: 1, two.session: 1, three.session: 0} {
		shared := rows(t, h.readers(session).OverlayOverlaps)
		if len(shared) != count || count == 1 && (shared[0].RootId != "root-a" || shared[0].Path != "main.go" || shared[0].OverlayCount != 2) {
			t.Fatalf("%s reads overlaps %+v", session, shared)
		}
	}

	tasks, err := h.services.Tasks.ListBySession(t.Context(), "", coordinator)
	testutil.FailErr(t, "list tasks", err)
	open, err := h.promotion.Read(t.Context(), coordinator, tasks, h.promotion.PlanSources())
	testutil.FailErr(t, "read results", errors.Join(open.Unread, err))
	plan, err := h.promotion.Plan(t.Context(), open)
	testutil.FailErr(t, "plan", err)
	order := rows(t, h.readers(coordinator).PromotionOrder)
	if len(order) != 3 || len(plan.Entries) != 3 {
		t.Fatalf("plan has %d entries and %d rows", len(plan.Entries), len(order))
	}
	for i, id := range plan.Wire().PromoteSequence {
		at := slices.IndexFunc(order, func(row recordrelations.PromotionOrderRow) bool { return row.OverlayId == id })
		if at < 0 || order[at].Position == nil || *order[at].Position != int64(i+1) || order[at].Promotable != 1 {
			t.Fatalf("%s is %d in the plan and reads %+v", id, i+1, order)
		}
	}
	mine := rows(t, h.readers(two.session).PromotionOrder)
	if len(mine) != 1 || mine[0].OverlayId != h.handle(t, two) || text(mine[0].After) != "[]" || text(mine[0].BlockedBy) != "[]" {
		t.Fatalf("a worker reads %+v", mine)
	}

	conflicts := func(when, status string) {
		t.Helper()
		if found := rows(t, h.readers(two.session).OverlayConflicts); len(found) != 1 || found[0].Status != status {
			t.Fatalf("%s: conflicts = %+v, want %s", when, found, status)
		}
	}
	// Each look answers for the project as it is then.
	conflicts("the project is unchanged", resultrelations.StatusClean)
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
	conflicts("someone else changed it", resultrelations.StatusConflict)
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main\n")
	conflicts("the change was undone", resultrelations.StatusClean)
}

// A result whose stored changes are gone still names what its worker
// reported, and says the list may be short. A path that fits no root is no
// file the reader can find, so it has no row.
func TestReportedPathsAreIncomplete(t *testing.T) {
	h := newHost(t)
	w := h.hire(t, "one")
	h.start(t, w, nil)
	write(t, h.edit(t, w, "root-b", "main.go"), "package main // one\n")
	h.finish(t, w)
	reported := *w.task
	reported.WorkspaceRoot, reported.WorkspaceOverlayPath = "", ""
	reported.Result = &api.WorkerResult{Status: "complete", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"@root-b/main.go", "@elsewhere/lost.go"}}}
	h.source.Tasks = func(*sql.Tx) resultrelations.Tasks { return oneTask{h.services.Tasks, &reported} }
	got, gaps := listed(t, h.readers(coordinator).OverlayPaths)
	if len(got) != 1 || len(gaps) != 1 || got[0].RootId != "root-b" || got[0].Path != "main.go" || got[0].ChangeKind != string(session.ChangeUnknown) || got[0].Complete != 0 {
		t.Fatalf("reported paths = %+v, missing %+v", got, gaps)
	}
	judged, gaps := listed(t, h.readers(coordinator).OverlayConflicts)
	if len(judged) != 1 || len(gaps) != 1 || judged[0].RootId != "root-b" || gaps[0].Subject != h.handle(t, w) {
		t.Fatalf("conflicts of reported paths = %+v, missing %+v", judged, gaps)
	}
}

// storing plans from lists of stored files that a test gives.
type storing struct {
	resultrelations.Promotion
	stored func(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, round string) ([]overlayplan.Path, bool, error)
}

func (s storing) PlanSources() promotionstate.PlanSources {
	from := s.Promotion.PlanSources()
	from.Stored = s.stored
	return from
}

func TestAnOverlapNamesItsRoot(t *testing.T) {
	h := newHost(t)
	for _, w := range []*hired{h.hire(t, "one"), h.hire(t, "two")} {
		h.start(t, w, nil)
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		h.finish(t, w)
	}
	h.source.Promotion = storing{h.source.Promotion, func(context.Context, *api.WorkerTask, []projectroot.RootRef, string) ([]overlayplan.Path, bool, error) {
		return []overlayplan.Path{{RootID: "root-a", Rel: "main.go"}, {Rel: "lost.go"}}, true, nil
	}}
	shared, gaps := listed(t, h.readers(coordinator).OverlayOverlaps)
	if len(shared) != 1 || shared[0].RootId != "root-a" || len(gaps) != 2 {
		t.Fatalf("results that share a file under no root read %+v, missing %+v", shared, gaps)
	}
}

// Every fact of an answer comes from its statement's snapshot: with no other
// connection left, results that carry, share and conflict still read the same.
func TestAnAnswerReadsOnlyItsSnapshot(t *testing.T) {
	h := newHost(t)
	base, child, rival := h.hire(t, "base"), h.hire(t, "child"), h.hire(t, "rival")
	h.round(t, base, nil, h.finish)
	h.round(t, base, nil, h.finish)
	h.start(t, child, base)
	h.start(t, rival, nil)
	for _, w := range []*hired{child, rival} {
		write(t, h.edit(t, w, "root-a", "main.go"), "package main // "+w.session+"\n")
		h.finish(t, w)
		_, err := h.merge.PreviewForSession(t.Context(), coordinator, w.task.ID, "", nil)
		testutil.FailErr(t, "preview", err)
	}
	write(t, filepath.Join(h.roots["root-a"], "main.go"), "package main // someone else\n")
	read := func() []any {
		t.Helper()
		var all []any
		for _, session := range []string{coordinator, child.session} {
			from := h.readers(session)
			paths, pathGaps := listed(t, from.OverlayPaths)
			overlaps, overlapGaps := listed(t, from.OverlayOverlaps)
			order, orderGaps := listed(t, from.PromotionOrder)
			conflicts, conflictGaps := listed(t, from.OverlayConflicts)
			spaces, spaceGaps := listed(t, from.Workspaces)
			origins, originGaps := listed(t, from.WorkspaceOrigins)
			included, includedGaps := listed(t, from.IncludedResults)
			all = append(all, paths, pathGaps, overlaps, overlapGaps, order, orderGaps, conflicts, conflictGaps,
				spaces, spaceGaps, origins, originGaps, included, includedGaps)
		}
		return all
	}
	want := read()
	for range h.db.Stats().Reader.MaxOpenConnections - 1 {
		held, err := h.db.BeginReadTx(t.Context())
		testutil.FailErr(t, "hold a connection", err)
		t.Cleanup(func() { _ = held.Rollback() })
	}
	session.SetRoundCheckpoints(func(jobID string) (string, bool) {
		t.Errorf("an answer looked up job %s outside its snapshot", jobID)
		return "", false
	})
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("with one connection the relations read %+v, want %+v", got, want)
	}
}

type oneTask struct {
	resultrelations.Tasks
	task *api.WorkerTask
}

func (o oneTask) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return []api.WorkerTask{*o.task}, nil
}

// A relation answers from its statement's snapshot, not from what committed
// after it was taken.
func TestRelationsReadOneSnapshot(t *testing.T) {
	h := newHost(t)
	w := h.hire(t, "one")
	h.start(t, w, nil)
	write(t, h.edit(t, w, "root-a", "main.go"), "package main // one\n")
	// hold keeps a snapshot of now and reads the relations from it.
	hold := func() func() [3]int {
		t.Helper()
		tx, err := h.db.BeginReadTx(t.Context())
		testutil.FailErr(t, "take snapshot", err)
		t.Cleanup(func() { _ = tx.Rollback() })
		var results int
		testutil.FailErr(t, "begin snapshot", tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_results`).Scan(&results))
		src := h.source
		src.Snapshot = func(context.Context) (*sql.Tx, func(), error) { return tx, func() {}, nil }
		var readers recordrelations.Readers
		resultrelations.Bind(&readers, src, recordrelations.Topology{SessionID: coordinator})
		return func() [3]int {
			// A landing drops the stored list, so the files may come from the report.
			paths, _ := listed(t, readers.OverlayPaths)
			order, _ := listed(t, readers.PromotionOrder)
			conflicts, _ := listed(t, readers.OverlayConflicts)
			return [3]int{len(paths), len(order), len(conflicts)}
		}
	}
	running := hold()
	h.finish(t, w)
	pending := hold()
	_, err := h.merge.PromoteOverlay(t.Context(), coordinator, w.task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote", err)
	landed := hold()
	if got := running(); got != [3]int{} {
		t.Fatalf("a snapshot taken before the result reads %v", got)
	}
	if got := pending(); got != [3]int{1, 1, 1} {
		t.Fatalf("a snapshot taken before the landing reads %v", got)
	}
	if got := landed(); got[1] != 0 || got[2] != 0 {
		t.Fatalf("a landed result still waits to land: %v", got)
	}
}
