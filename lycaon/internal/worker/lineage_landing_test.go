package worker

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

// modelJob is a job as the model knows it: who ran it and what it was built on.
type modelJob struct {
	id, worker string
	builtOn    string
	status     api.WorkerMergeStatus
	shelved    bool
}

// lineageHistory runs one random history of workers against the product and a
// model of it. Every job writes a file of its own and rewrites its worker's.
type lineageHistory struct {
	*retainedLaneFixture
	rng     *rand.Rand
	jobs    map[string]*modelJob
	order   []string
	workers map[string]string // name to worker id
	base    map[string]string // name to the job its first round starts on
	latest  map[string]string // name to its latest job
	running map[string]*api.WorkerTask
	project map[string]string
	steps   []string
}

func newLineageHistory(t *testing.T, seed uint64) *lineageHistory {
	t.Helper()
	f := newRetainedLaneFixture(t, map[string][]byte{"seed.txt": []byte("seed")})
	coordinator, err := f.manager.CheckpointCoordinator()
	testutil.FailErr(t, "checkpoint coordinator", err)
	f.lanes.Checkpoints = coordinator
	return &lineageHistory{
		retainedLaneFixture: f, rng: rand.New(rand.NewPCG(seed, 1)),
		jobs: map[string]*modelJob{}, workers: map[string]string{}, base: map[string]string{},
		latest: map[string]string{}, running: map[string]*api.WorkerTask{}, project: map[string]string{"seed.txt": "seed"},
	}
}

func (h *lineageHistory) note(format string, args ...any) {
	h.steps = append(h.steps, fmt.Sprintf(format, args...))
}

func (h *lineageHistory) fail(t *testing.T, format string, args ...any) {
	t.Helper()
	t.Fatalf("%s\nhistory:\n  %s", fmt.Sprintf(format, args...), strings.Join(h.steps, "\n  "))
}

func (h *lineageHistory) must(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		h.fail(t, "%s: %v", what, err)
	}
}

// unlanded is the chain from jobID down to the first job the project holds.
func (h *lineageHistory) unlanded(jobID string) []string {
	var chain []string
	for jobID != "" && h.jobs[jobID].status != api.WorkerMergeStatusMerged {
		chain = append(chain, jobID)
		jobID = h.jobs[jobID].builtOn
	}
	return chain
}

// cleanPoint is the newest job from jobID down that holds nothing refused.
func (h *lineageHistory) cleanPoint(jobID string) string {
	chain := h.unlanded(jobID)
	for i := len(chain) - 1; i >= 0; i-- {
		if h.jobs[chain[i]].status.IsRefused() {
			if i+1 < len(chain) {
				return chain[i+1]
			}
			return ""
		}
	}
	if len(chain) == 0 {
		return ""
	}
	return jobID
}

func (h *lineageHistory) finished(match func(*modelJob) bool) []string {
	var ids []string
	for _, id := range h.order {
		if job := h.jobs[id]; h.running[job.worker] == nil || h.latest[job.worker] != id {
			if match(job) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func (h *lineageHistory) pending() []string {
	return h.finished(func(j *modelJob) bool { return j.status == api.WorkerMergeStatusPending })
}

func pick[T any](rng *rand.Rand, from []T) (T, bool) {
	if len(from) == 0 {
		var none T
		return none, false
	}
	return from[rng.IntN(len(from))], true
}

// hire adds a worker whose first round starts on base, or on the project.
func (h *lineageHistory) hire(t *testing.T, base string) string {
	name := fmt.Sprintf("w%d", len(h.workers))
	child := "child-" + name
	now := timelayout.Format(time.Now().UTC())
	_, err := h.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, child, testdbseed.DefaultProjectID, now, now, now)
	h.must(t, "child session", err)
	w, err := h.records.CreateWorker(t.Context(), h.coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: "write", ChildSessionID: child,
	})
	h.must(t, "create worker", err)
	h.workers[name], h.base[name] = w.WorkerID, base
	h.note("hire %s on %q", name, base)
	return name
}

func (h *lineageHistory) start(t *testing.T, name string) {
	id := fmt.Sprintf("job-%d", len(h.jobs))
	tip, scope := h.latest[name], &api.TaskScope{Mode: api.TaskScopeModeWrite}
	first := tip == ""
	if first {
		tip, scope.BaseOverlayID = h.base[name], h.base[name]
	}
	job := &modelJob{id: id, worker: name, builtOn: h.cleanPoint(tip)}
	h.note("start %s for %s on %q", id, name, job.builtOn)
	_, err := h.queue.Enqueue(t.Context(), api.WorkerTask{
		ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-" + name,
		WorkspacePath: h.source, WorkspaceRootID: "root-id", Scope: scope, AgentType: "implementer", Prompt: id, Brief: id,
	})
	h.must(t, "enqueue", err)
	spec := workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"}
	if !first {
		spec.Instruction = "go on"
	}
	_, err = h.records.AdmitRound(t.Context(), h.coord, workerrecords.Op{ID: "admit-" + id}, h.workers[name], spec)
	h.must(t, "admit round", err)
	claimed, err := h.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	h.must(t, "claim", err)
	if claimed == nil || claimed.ID != id {
		h.fail(t, "claimed %+v, want %s", claimed, id)
	}
	task, err := h.queue.Branches.ClaimWorkerBranch(t.Context(), id)
	h.must(t, "claim branch", err)
	task.ClaimToken = claimed.ClaimToken

	holds := h.unlanded(job.builtOn)
	for _, other := range h.order {
		_, err := os.Stat(filepath.Join(task.WorkspaceRoot, other+".txt"))
		carried, landed := slices.Contains(holds, other), h.jobs[other].status == api.WorkerMergeStatusMerged
		if present := err == nil; present && !carried && !landed || !present && carried {
			h.fail(t, "%s starts with the changes of %s = %v, but it is built on %v", id, other, present, holds)
		}
	}
	h.jobs[id], h.latest[name], h.running[name] = job, id, task
	h.order = append(h.order, id)
	h.checkBase(t, name, first)
}

// checkBase requires the worker's frame and its row on the board to say the same as its workspace: a
// rejection took the result it was started on out of it, or not.
func (h *lineageHistory) checkBase(t *testing.T, name string, first bool) {
	base := h.base[name]
	leftOut := false
	if base != "" && len(h.unlanded(base)) > 0 && h.cleanPoint(base) != base {
		_, err := os.Stat(filepath.Join(h.running[name].WorkspaceRoot, base+".txt"))
		leftOut = errors.Is(err, os.ErrNotExist)
	}
	frame, ok, err := h.records.RoundFrame(t.Context(), workerrecords.Actor{SessionID: "child-" + name, Role: workerrecords.RoleWorker, PrincipalID: "child-" + name})
	h.must(t, "round frame", err)
	if !ok || frame.StartRejected != leftOut {
		h.fail(t, "%s is told that its base was left out = %v, want %v", name, frame.StartRejected, leftOut)
	}
	if !first {
		return // The board then tells what became of the worker's own changes.
	}
	board, err := workerroster.Source{Reader: workerops.Reader{Records: h.records, Jobs: h.queue.reads}}.Board(t.Context(), "coord")
	h.must(t, "board", err)
	i := slices.IndexFunc(board, func(w api.BoardWorker) bool { return w.WorkerID == h.workers[name] })
	if i < 0 || (board[i].WorkspaceState == api.WorkerRosterWorkspaceStateReset) != leftOut {
		h.fail(t, "the board has %s at %+v, and its base was left out = %v", name, board, leftOut)
	}
}

// finish ends a round, sometimes after an attempt whose checkpoint was published
// and whose outcome was not recorded, and sometimes as a failure.
func (h *lineageHistory) finish(t *testing.T, name string) {
	task := h.running[name]
	write := func(rel, content string) {
		h.must(t, "write "+rel, os.WriteFile(filepath.Join(task.WorkspaceRoot, rel), []byte(content), 0o644))
	}
	write(task.ID+".txt", task.ID)
	complete := func() (bool, error) {
		return h.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"})
	}
	draft := task.ID + "-draft.txt"
	if h.rng.IntN(3) == 0 {
		h.note("lose the outcome of %s", task.ID)
		write(draft, "draft")
		write(name+".txt", "draft")
		_, err := h.db.ExecContext(t.Context(), `CREATE TRIGGER lose_outcome BEFORE UPDATE OF settled_at ON worker_rounds BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		h.must(t, "install fault", err)
		if _, err := complete(); err == nil {
			h.fail(t, "%s settled under a failing store", task.ID)
		}
		_, err = h.db.ExecContext(t.Context(), `DROP TRIGGER lose_outcome`)
		h.must(t, "remove fault", err)
		h.must(t, "drop draft", os.Remove(filepath.Join(task.WorkspaceRoot, draft)))
	}
	write(name+".txt", task.ID)
	var won bool
	var err error
	if h.rng.IntN(4) == 0 {
		h.note("fail %s", task.ID)
		won, err = h.queue.Fail(t.Context(), task, errors.New("stopped"))
	} else {
		h.note("complete %s", task.ID)
		won, err = complete()
	}
	if err != nil || !won {
		h.fail(t, "end %s: won=%v err=%v", task.ID, won, err)
	}
	h.must(t, "deliver outcome", h.queue.MarkOutcomeDelivered(t.Context(), task.ID))
	delete(h.running, name)
	if job := h.jobs[task.ID]; !job.status.IsRefused() {
		job.status = api.WorkerMergeStatusPending
	}
}

// land previews and lands a result, and expects exactly the unlanded jobs it is
// built on to land with it, and every other open result that holds one of them
// to be compared with the project it moved.
func (h *lineageHistory) land(t *testing.T, id string) {
	chain := h.unlanded(id)
	h.note("land %s with %v", id, chain[1:])
	var affected []string
	for _, other := range h.pending() {
		held := h.unlanded(other)
		if !slices.Contains(chain, other) && slices.ContainsFunc(chain, func(landing string) bool { return slices.Contains(held, landing) }) {
			affected = append(affected, other)
		}
	}
	if _, err := h.merge.PreviewForSession(t.Context(), "coord", id, "", nil); err != nil {
		h.fail(t, "preview %s: %v", id, err)
	}
	out, err := h.merge.PromoteOverlay(t.Context(), "coord", id, api.PromoteOverlayInput{})
	if err != nil || out.Status != api.WorkerMergeStatusMerged {
		h.fail(t, "land %s = %+v, %v", id, out, err)
	}
	if got, want := slices.Sorted(slices.Values(out.CarriedJobIDs)), slices.Sorted(slices.Values(chain[1:])); !slices.Equal(got, want) {
		h.fail(t, "%s landed with %v, want %v", id, got, want)
	}
	var compared []string
	for _, rebased := range out.Rebased {
		compared = append(compared, rebased.OverlayID)
	}
	slices.Sort(compared)
	slices.Sort(affected)
	if !slices.Equal(compared, affected) {
		h.fail(t, "landing %s compared %v with the project, want %v", id, compared, affected)
	}
	for _, landed := range slices.Backward(chain) {
		job := h.jobs[landed]
		job.status = api.WorkerMergeStatusMerged
		h.project[landed+".txt"], h.project[job.worker+".txt"] = landed, landed
	}
}

// interrupt stops a landing after its effects. While its lease runs, no result
// that shares changes with it can land; after that, whatever comes next repairs it.
func (h *lineageHistory) interrupt(t *testing.T, id string) {
	hook := &stackedPromotionHook{crash: true}
	h.merge.Scans = hook
	crashDuring(t, func() { _, _ = h.merge.PromoteOverlay(t.Context(), "coord", id, api.PromoteOverlayInput{}) })
	h.merge.Scans = nil
	var related []string
	for _, other := range h.pending() {
		if other == id {
			continue
		}
		shares := slices.ContainsFunc(h.unlanded(other), func(held string) bool { return slices.Contains(h.unlanded(id), held) })
		if shares {
			related = append(related, other)
		}
		unsettled, err := h.queue.Branches.LandingUnsettled(t.Context(), other)
		if err != nil || unsettled != shares {
			h.fail(t, "%s shares changes with the landing of %s = %v, %v, want %v", other, id, unsettled, err, shares)
		}
	}
	h.note("interrupt %s, shared by %v", id, related)
	for _, other := range related {
		_, err := h.merge.PromoteOverlay(t.Context(), "coord", other, api.PromoteOverlayInput{})
		h.wantCode(t, err, policycode.OverlayPromoteParentLanding.String())
	}
	_, err := h.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, id)
	h.must(t, "expire lease", err)
	if next, ok := pick(h.rng, related); ok {
		h.land(t, next)
		return
	}
	h.must(t, "recover", h.merge.RecoverOrphanedMergeApplies(t.Context()))
}

func (h *lineageHistory) wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *toolrejection.ToolReject
	if !errors.As(err, &refusal) || refusal.Code.String() != code {
		h.fail(t, "err = %v, want %s", err, code)
	}
}

func (h *lineageHistory) reject(t *testing.T, id string) {
	h.note("reject %s", id)
	worker := h.jobs[id].worker
	out, err := h.merge.RejectOverlay(t.Context(), "coord", id, "no")
	if h.running[worker] != nil {
		h.wantCode(t, err, policycode.OverlayRejectWorkerWorking.String())
		return
	}
	h.must(t, "reject", err)
	var later, orphaned []string
	for _, other := range h.order {
		job := h.jobs[other]
		if other == id || job.status.IsRefused() || !slices.Contains(h.unlanded(other), id) {
			continue
		}
		if job.worker == worker {
			later = append(later, other)
		} else {
			orphaned = append(orphaned, other)
		}
	}
	h.jobs[id].status = api.WorkerMergeStatusRejected
	for _, other := range later {
		h.jobs[other].status = api.WorkerMergeStatusRejected
	}
	for _, other := range orphaned {
		h.jobs[other].status = api.WorkerMergeStatusOrphaned
	}
	for _, refused := range slices.Concat([]string{id}, later, orphaned) {
		if _, err := h.merge.PromoteOverlay(t.Context(), "coord", refused, api.PromoteOverlayInput{}); err == nil {
			h.fail(t, "%s landed after it was refused", refused)
		}
	}
	slices.Sort(later)
	slices.Sort(orphaned)
	if got := slices.Sorted(slices.Values(out.Later)); !slices.Equal(got, later) || !slices.Equal(out.Orphaned, orphaned) {
		h.fail(t, "rejecting %s took %v and %v with it, want %v and %v", id, got, out.Orphaned, later, orphaned)
	}
}

func (h *lineageHistory) shelve(t *testing.T, id string) {
	h.note("shelve %s", id)
	names, _, err := h.records.NamesByJob(t.Context(), id)
	h.must(t, "names of "+id, err)
	_, err = h.records.SetChange(t.Context(), h.coord, workerrecords.Op{ID: "shelve-" + id}, names.Handle, workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
	h.must(t, "shelve", err)
	h.jobs[id].shelved = true
}

// check compares every job's record and the whole project with the model.
func (h *lineageHistory) check(t *testing.T) {
	for _, id := range h.order {
		task, ok := h.queue.reads.Get(id)
		if !ok || task.MergeStatus != h.jobs[id].status {
			h.fail(t, "%s is %q, want %q", id, task.MergeStatus, h.jobs[id].status)
		}
		change := ""
		switch status := h.jobs[id].status; {
		case status == api.WorkerMergeStatusMerged:
			change = workerrecords.ChangeLanded
		case status.IsRefused():
			change = workerrecords.ChangeRejected
		}
		names, _, err := h.records.NamesByJob(t.Context(), id)
		h.must(t, "names of "+id, err)
		if change == "" || names.Handle == "" {
			continue
		}
		changes, err := h.records.Dispositions(t.Context(), h.coord, h.workers[h.jobs[id].worker])
		h.must(t, "dispositions", err)
		if !slices.ContainsFunc(changes, func(d workerrecords.Disposition) bool { return d.ResultID == names.Handle && d.ChangeState == change }) {
			h.fail(t, "%s is not recorded as %s: %+v", id, change, changes)
		}
	}
	got := map[string]string{}
	entries, err := os.ReadDir(h.source)
	h.must(t, "read project", err)
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(h.source, entry.Name()))
		h.must(t, "read "+entry.Name(), err)
		got[entry.Name()] = string(content)
	}
	if !maps.Equal(got, h.project) {
		h.fail(t, "project = %v, want %v", got, h.project)
	}
}

func (h *lineageHistory) step(t *testing.T) {
	var idle, busy []string
	for _, name := range slices.Sorted(maps.Keys(h.workers)) {
		if h.running[name] != nil {
			busy = append(busy, name)
		} else {
			idle = append(idle, name)
		}
	}
	act := func(from []string, do func(*testing.T, string)) {
		if id, ok := pick(h.rng, from); ok {
			do(t, id)
		}
	}
	open := h.finished(func(j *modelJob) bool { return j.status == api.WorkerMergeStatusPending && !j.shelved })
	switch roll := h.rng.IntN(20); {
	case roll < 2 && len(h.workers) < 4 || len(h.workers) == 0:
		base := ""
		if h.rng.IntN(2) == 0 {
			base, _ = pick(h.rng, h.finished(func(*modelJob) bool { return true }))
		}
		h.hire(t, base)
	case roll < 7:
		act(idle, h.start)
	case roll < 12:
		act(busy, h.finish)
	case roll < 15:
		act(open, h.land)
	case roll < 16:
		act(open, h.interrupt)
	case roll < 19:
		act(h.pending(), h.reject)
	default:
		act(open, h.shelve)
	}
}

// What a result was built on decides everything about it: which results land with
// it, which a rejection takes along, what a next round starts from. That holds
// over every order of rounds, stacking, landings, rejections and interruptions,
// and no change lands that was rejected or lands twice.
func TestAResultLandsWithExactlyWhatItWasBuiltOn(t *testing.T) {
	for seed := range uint64(16) {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			h := newLineageHistory(t, seed)
			for range 40 {
				h.step(t)
				h.check(t)
			}
		})
	}
}

// A result that lands inside another one also moves the project for whatever was
// built on it alone. Random histories seldom reach that shape.
func TestALandingComparesWhatWasBuiltOnTheResultsItCarries(t *testing.T) {
	h := newLineageHistory(t, 0)
	round := func(worker string) string {
		h.start(t, worker)
		h.finish(t, worker)
		return h.latest[worker]
	}
	first := h.hire(t, "")
	shared := round(first)
	round(h.hire(t, shared))
	h.land(t, round(first))
	h.check(t)
}

// A base may be rejected before the worker's first preparation, or lose its place because of what it
// was built on itself.
func TestAWorkerWhoseBaseWasRejectedFirstIsToldSo(t *testing.T) {
	h := newLineageHistory(t, 0)
	round := func(worker string) string {
		h.start(t, worker)
		h.finish(t, worker)
		return h.latest[worker]
	}
	bottom := round(h.hire(t, ""))
	middle := round(h.hire(t, bottom))
	onMiddle, onBottom := h.hire(t, middle), h.hire(t, bottom)
	h.reject(t, bottom)
	for _, worker := range []string{onBottom, onMiddle} {
		round(worker)
		h.start(t, worker)
	}
}

// A worker cannot start on a round that has no result yet.
func TestAStackedLaneNeedsAFinishedBase(t *testing.T) {
	f := newRetainedLaneFixture(t, map[string][]byte{"seed.txt": []byte("seed")})
	base := f.startRound(t, "job-base", true)
	second, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-second"}, workerrecords.WorkerSpec{Name: "second", AgentType: "implementer", ScopeMode: "write"})
	testutil.FailErr(t, "create worker", err)
	id, err := f.queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", WorkspacePath: f.source, WorkspaceRootID: "root-id",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: "job-base"}, AgentType: "implementer", Prompt: "go", Brief: "go",
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-second"}, second.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	task, _ := f.queue.reads.Get(id)
	if _, _, err := f.lanes.Prepare(t.Context(), task, f.roots); !errors.Is(err, workerlane.ErrStackedBaseUnavailable) {
		t.Fatalf("a lane was prepared on a running round: %v", err)
	}

	testutil.FailErr(t, "change base", os.WriteFile(filepath.Join(base.WorkspaceRoot, "added.txt"), []byte("from base"), 0o644))
	f.completeRound(t, base)
	if _, _, err := f.lanes.Prepare(t.Context(), task, f.roots); !errors.Is(err, workerlane.ErrHandleStale) {
		t.Fatalf("base without a checkpoint store: %v", err)
	}
	f.lanes.Checkpoints, err = f.manager.CheckpointCoordinator()
	testutil.FailErr(t, "open checkpoint coordinator", err)
	root, prepared, err := f.lanes.Prepare(t.Context(), task, f.roots)
	if err != nil || !prepared {
		t.Fatalf("prepare stacked lane: prepared=%v err=%v", prepared, err)
	}
	got, err := os.ReadFile(filepath.Join(root, "added.txt"))
	if err != nil || string(got) != "from base" {
		t.Fatalf("stacked lane contains %q, %v", got, err)
	}
}

func TestRejectionReleasesTouchesOfExactlyTheRefusedJobs(t *testing.T) {
	h := newLineageHistory(t, 0)
	coord := workerworkspace.New(nil, nil, nil)
	t.Cleanup(coord.Close)
	h.merge.Coord = coord
	start := func(name string) string {
		h.start(t, name)
		id := h.latest[name]
		coord.Touches.BeginJob(id)
		coord.Touches.RecordTouch(id, layeredfs.QualifiedPath{RootID: "root-id", Rel: id + ".txt"}, h.roots, "root-id")
		return id
	}
	check := func(id string, kept bool) {
		t.Helper()
		paths, complete := coord.Touches.Lookup(id)
		if complete != kept || (len(paths) != 0) != kept {
			t.Fatalf("touches of %s: paths=%v complete=%v want kept=%v", id, paths, complete, kept)
		}
	}
	first := h.hire(t, "")
	base := start(first)
	h.finish(t, first)
	stacked := h.hire(t, base)
	child := start(stacked)
	h.finish(t, stacked)
	separate := h.hire(t, "")
	independent := start(separate)
	h.finish(t, separate)
	later := start(first)
	h.reject(t, base)
	for _, id := range []string{base, child, independent, later} {
		check(id, true)
	}
	h.finish(t, first)
	h.reject(t, base)
	for _, id := range []string{base, child, later} {
		check(id, false)
	}
	check(independent, true)
}
