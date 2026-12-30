package resultlineage_test

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/pkg/api"
)

// history is workers that hold changes as plain sets, so what a result carries
// is known without reading any lineage.
type history struct {
	t       *testing.T
	workers [][]string
	results map[string]*made
	order   []string
	// stored holds every published checkpoint, also those no result accounts for.
	stored  map[string]point
	project map[string]bool
	refused map[string]bool
	landing string
	next    int
}

type made struct {
	result  resultlineage.Result
	holds   map[string]bool
	started map[string]bool
}

type point struct {
	parents []string
	holds   map[string]bool
}

func (h *history) lineage() *resultlineage.Lineage {
	results := make([]resultlineage.Result, 0, len(h.order))
	for _, job := range h.order {
		results = append(results, h.results[job].result)
	}
	return resultlineage.New(results, func(id string) (resultlineage.Checkpoint, error) {
		p, ok := h.stored[id]
		if !ok {
			return resultlineage.Checkpoint{}, fmt.Errorf("no checkpoint %s", id)
		}
		return resultlineage.Checkpoint{Parents: p.parents}, nil
	})
}

func (h *history) publish(worker int, start string) string {
	h.next++
	job := fmt.Sprintf("w%d-%d", worker, h.next)
	holds := map[string]bool{job: true}
	var parents []string
	if start != "" {
		parents = []string{start}
		maps.Copy(holds, h.stored[start].holds)
	}
	h.stored["cp-"+job] = point{parents: parents, holds: holds}
	return job
}

func (h *history) finish(worker int, start string) {
	job := h.publish(worker, start)
	started := map[string]bool{}
	if start != "" {
		started = h.stored[start].holds
	}
	h.results[job] = &made{
		result: resultlineage.Result{JobID: job, CheckpointID: "cp-" + job, Status: api.WorkerMergeStatusPending},
		holds:  h.stored["cp-"+job].holds, started: started,
	}
	h.order = append(h.order, job)
	h.workers[worker] = append(h.workers[worker], job)
}

// nextStart is where the worker's next round begins, as its lane decides it.
func (h *history) nextStart(worker int) (string, bool) {
	last := h.results[h.workers[worker][len(h.workers[worker])-1]]
	switch last.result.Status {
	case api.WorkerMergeStatusPending:
		return last.result.CheckpointID, true
	case api.WorkerMergeStatusMerged:
		return "", true
	case api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned:
		start, refused, err := h.lineage().BuildOn(last.result.JobID)
		if err != nil || !refused {
			h.t.Fatalf("refused=%v: %v", refused, err)
		}
		h.checkRestart(last, start)
		return start, true
	default:
		return "", false
	}
}

func (h *history) checkRestart(last *made, start string) {
	h.t.Helper()
	if start == "" {
		// Nothing it began from may still be wanted.
		for _, job := range h.order {
			r := h.results[job]
			if last.started[job] && r.result.Status == api.WorkerMergeStatusPending && !h.blocked(r) {
				h.t.Fatalf("%s restarts from the project, and %s could still land", last.result.JobID, job)
			}
		}
		return
	}
	held := h.stored[start].holds
	for job := range held {
		if h.refused[job] {
			h.t.Fatalf("%s restarts from %s, which holds rejected %s", last.result.JobID, start, job)
		}
		if !last.started[job] {
			h.t.Fatalf("%s restarts from %s, which it never began from", last.result.JobID, start)
		}
	}
	for _, job := range h.order {
		r := h.results[job]
		if last.started[job] && !h.blocked(r) && !h.refused[job] && !h.project[job] && !held[job] {
			h.t.Fatalf("%s restarts from %s and loses %s", last.result.JobID, start, job)
		}
	}
}

func (h *history) blocked(r *made) bool {
	for job := range r.holds {
		if h.refused[job] {
			return true
		}
	}
	return false
}

// checkLandings compares the landings in a result's way with the changes both hold.
func (h *history) checkLandings(job string) {
	h.t.Helper()
	var want []string
	if h.landing != "" && h.landing != job {
		for held := range h.results[job].holds {
			if h.results[h.landing].holds[held] && !h.project[held] {
				want = []string{h.landing}
			}
		}
	}
	if got, err := h.lineage().Landings(job); err != nil || !slices.Equal(got, want) {
		h.t.Fatalf("landings that share changes with %s: %v, %v, want %v", job, got, err, want)
	}
}

func (h *history) land(job string, interrupt bool) {
	h.t.Helper()
	r := h.results[job]
	h.checkLandings(job)
	line, err := h.lineage().Of(job)
	if err != nil {
		h.t.Fatalf("read what %s carries: %v", job, err)
	}
	want := resultlineage.Block("")
	switch {
	case h.blocked(r):
		want = resultlineage.BlockRefused
	case h.landing != "" && r.holds[h.landing]:
		want = resultlineage.BlockLanding
	}
	got := resultlineage.Block("")
	if line.Obstacle != nil {
		got = line.Obstacle.Block
	}
	if got != want {
		h.t.Fatalf("landing %s, which holds %v: blocked by %q, want %q", job, slices.Sorted(maps.Keys(r.holds)), got, want)
	}
	if want != "" {
		return
	}
	if interrupt {
		r.result.Status, h.landing = api.WorkerMergeStatusApplying, job
		return
	}
	settle := []string{job}
	for _, carried := range line.Unlanded {
		settle = append(settle, carried.JobID)
	}
	for _, id := range settle {
		if h.project[id] {
			h.t.Fatalf("landing %s applies %s again", job, id)
		}
		h.project[id] = true
		h.results[id].result.Status = api.WorkerMergeStatusMerged
	}
	for id := range r.holds {
		if !h.project[id] {
			h.t.Fatalf("landing %s leaves %s unsettled", job, id)
		}
	}
	if h.landing == job {
		h.landing = ""
	}
}

func (h *history) reject(job string) {
	h.t.Helper()
	found, unread := h.lineage().CarriedBy(job)
	var carriers []string
	for _, r := range found {
		carriers = append(carriers, r.JobID)
	}
	var want []string
	for _, id := range h.order {
		if r := h.results[id]; id != job && r.holds[job] && r.result.Status.IsInFlight() {
			want = append(want, id)
		}
	}
	if len(unread) > 0 || !slices.Equal(carriers, want) {
		h.t.Fatalf("rejecting %s: carried by %v (unread %v), want %v", job, carriers, unread, want)
	}
	h.refused[job], h.results[job].result.Status = true, api.WorkerMergeStatusRejected
	for _, id := range carriers {
		if id == h.landing {
			h.t.Fatalf("%s is landing while %s, which it carries, was open to rejection", id, job)
		}
		h.results[id].result.Status = api.WorkerMergeStatusOrphaned
	}
}

// Any history of stacked workers, retried rounds, landings, interrupted
// landings and rejections lands each change once, never lands rejected work,
// and restarts a worker from the newest work that is still wanted.
func TestALineageAnswersAsTheLandingDoes(t *testing.T) {
	const histories, steps = 4000, 14
	for seed := range uint64(histories) {
		random := rand.New(rand.NewPCG(seed, 1))
		h := &history{
			t: t, results: map[string]*made{}, stored: map[string]point{},
			project: map[string]bool{}, refused: map[string]bool{},
		}
		for range steps {
			h.step(random)
		}
	}
}

func (h *history) step(random *rand.Rand) {
	var pending []string
	for _, job := range h.order {
		if h.results[job].result.Status == api.WorkerMergeStatusPending {
			pending = append(pending, job)
		}
	}
	switch action := random.IntN(9); {
	case len(h.workers) == 0 || action == 0:
		h.workers = append(h.workers, nil)
		h.finish(len(h.workers)-1, "")
	case action == 1 && len(pending) > 0:
		h.workers = append(h.workers, nil)
		h.finish(len(h.workers)-1, h.results[pending[random.IntN(len(pending))]].result.CheckpointID)
	case action <= 3:
		worker := random.IntN(len(h.workers))
		if start, ok := h.nextStart(worker); ok {
			if random.IntN(3) == 0 {
				h.publish(worker, start)
			}
			h.finish(worker, start)
		}
	case action == 4 && h.landing != "":
		h.results[h.landing].result.Status = api.WorkerMergeStatusPending
		job := h.landing
		h.landing = ""
		h.land(job, false)
	case action <= 6 && len(pending) > 0:
		h.land(pending[random.IntN(len(pending))], h.landing == "" && random.IntN(3) == 0)
	case len(pending) > 0:
		if job := pending[random.IntN(len(pending))]; h.landing == "" || !h.results[h.landing].holds[job] {
			h.reject(job)
		}
	}
}

// A checkpoint that no result accounts for blocks whatever carries it, and a
// start that cannot be read is an error, never an empty answer.
func TestAnUnaccountedStartIsNeverIgnored(t *testing.T) {
	stored := map[string][]string{"cp-a": {"attempt"}, "attempt": nil, "cp-b": {"gone"}}
	lineage := resultlineage.New([]resultlineage.Result{
		{JobID: "a", CheckpointID: "cp-a", Status: api.WorkerMergeStatusPending},
		{JobID: "b", CheckpointID: "cp-b", Status: api.WorkerMergeStatusPending},
		{JobID: "c", StartsFrom: []string{"cp-a"}},
		{JobID: "d", CheckpointID: "cp-d", Status: api.WorkerMergeStatusApplying},
		{JobID: "e", Status: api.WorkerMergeStatusPending},
	}, func(id string) (resultlineage.Checkpoint, error) {
		parents, ok := stored[id]
		if !ok {
			return resultlineage.Checkpoint{}, fmt.Errorf("no checkpoint %s", id)
		}
		return resultlineage.Checkpoint{Parents: parents}, nil
	})
	for _, job := range []string{"a", "c"} {
		line, err := lineage.Of(job)
		if err != nil || line.Obstacle == nil || line.Obstacle.Block != resultlineage.BlockUnknown {
			t.Errorf("%s: %+v, %v", job, line, err)
		}
	}
	for _, job := range []string{"c", "e"} {
		if start, _, err := lineage.BuildOn(job); !errors.Is(err, resultlineage.ErrNotStored) {
			t.Errorf("building on %s, whose changes are not stored, starts from %q: %v", job, start, err)
		}
	}
	if start, _, err := lineage.BuildOn("a"); !errors.Is(err, resultlineage.ErrUnaccounted) {
		t.Errorf("building on a, which carries an unaccounted checkpoint, starts from %q: %v", start, err)
	}
	if line, err := lineage.Of("b"); err == nil {
		t.Errorf("an unreadable start answered %+v", line)
	}
	if carriers, unread := lineage.CarriedBy("a"); len(carriers) != 1 || carriers[0].JobID != "c" || !slices.Equal(unread, []string{"b", "d"}) {
		t.Errorf("carried by %v, unread %v", carriers, unread)
	}
	if landings, err := lineage.Landings("a"); err != nil || !slices.Equal(landings, []string{"d"}) {
		t.Errorf("landings in the way: %v, %v", landings, err)
	}
	if landings, err := lineage.Landings("b"); err == nil {
		t.Errorf("an unreadable start is in the way of %v", landings)
	}
	if landings, err := lineage.Landed("d").Landings("b"); err != nil || len(landings) != 0 {
		t.Errorf("landings in the way while nothing lands: %v, %v", landings, err)
	}
}

// A worker starts with everything below it that was not rejected, or it does not
// start. The chains take every status a result can have, at every depth, and a
// checkpoint published under the id of no result.
func TestAStartLeavesOutOnlyRejectedWork(t *testing.T) {
	const depth, elsewhere = 4, api.WorkerMergeStatus("published under another id")
	layers := append(api.AllWorkerMergeStatusValues(), elsewhere)
	chain := make([]api.WorkerMergeStatus, depth)
	var each func(at int)
	each = func(at int) {
		if at < depth {
			for _, chain[at] = range layers {
				each(at + 1)
			}
			return
		}
		var results []resultlineage.Result
		for i, status := range chain {
			if status != elsewhere {
				results = append(results, resultlineage.Result{JobID: fmt.Sprint("job-", i), Status: status})
			}
		}
		lineage := resultlineage.New(results, func(id string) (resultlineage.Checkpoint, error) {
			var i int
			if _, err := fmt.Sscanf(id, "cp-%d", &i); err != nil {
				return resultlineage.Checkpoint{}, err
			}
			made := resultlineage.Checkpoint{Publisher: fmt.Sprint("job-", i)}
			if i+1 < depth {
				made.Parents = []string{fmt.Sprint("cp-", i+1)}
			}
			return made, nil
		})
		// The project holds what landed and everything below it.
		open := chain
		if landed := slices.Index(chain, api.WorkerMergeStatusMerged); landed >= 0 {
			open = chain[:landed]
		}
		start, _, err := lineage.RestartPoint("cp-0")
		if slices.Contains(open, elsewhere) {
			if !errors.Is(err, resultlineage.ErrUnaccounted) {
				t.Fatalf("%q starts from %q: %v", chain, start, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("%q does not start: %v", chain, err)
		}
		from := len(open)
		if start != "" {
			if _, err := fmt.Sscanf(start, "cp-%d", &from); err != nil {
				t.Fatalf("read the start %q: %v", start, err)
			}
		}
		if from > len(open) || from > 0 && !open[from-1].IsRefused() || slices.ContainsFunc(open[from:], api.WorkerMergeStatus.IsRefused) {
			t.Fatalf("%q starts from %q", chain, start)
		}
	}
	each(0)
}

func TestDuplicateAndContradictedClaimsAndUnknownMiddleCheckpoint(t *testing.T) {
	t.Run("duplicate_claim_is_unaccounted", func(t *testing.T) {
		stored := map[string]resultlineage.Checkpoint{
			"cp-shared": {Parents: nil, Publisher: "lane-1"},
			"cp-child":  {Parents: []string{"cp-shared"}, Publisher: "lane-2"},
		}
		l := resultlineage.New([]resultlineage.Result{
			{JobID: "job-a", WorkerID: "w1", CheckpointID: "cp-shared", Status: api.WorkerMergeStatusPending},
			{JobID: "job-b", WorkerID: "w2", CheckpointID: "cp-shared", Status: api.WorkerMergeStatusPending},
			{JobID: "job-c", WorkerID: "w3", CheckpointID: "cp-child", Status: api.WorkerMergeStatusPending},
		}, func(id string) (resultlineage.Checkpoint, error) {
			return stored[id], nil
		})
		line, err := l.Of("job-c")
		if err != nil {
			t.Fatalf("Of(job-c): %v", err)
		}
		if line.Obstacle == nil || line.Obstacle.Block != resultlineage.BlockUnknown || line.Obstacle.CheckpointID != "cp-shared" {
			t.Fatalf("duplicate claim obstacle = %+v, want BlockUnknown for cp-shared", line.Obstacle)
		}
		_, unread := l.CarriedBy("job-a")
		if !slices.Contains(unread, "job-c") {
			t.Fatalf("CarriedBy(job-a) unread = %v, want job-c", unread)
		}
	})

	t.Run("contradicted_job_publisher_is_unaccounted", func(t *testing.T) {
		stored := map[string]resultlineage.Checkpoint{
			"cp-1":     {Parents: nil, Publisher: "job-real"},
			"cp-child": {Parents: []string{"cp-1"}, Publisher: "job-child"},
		}
		l := resultlineage.New([]resultlineage.Result{
			{JobID: "job-real", Status: api.WorkerMergeStatusPending},
			{JobID: "job-wrong", CheckpointID: "cp-1", Status: api.WorkerMergeStatusPending},
			{JobID: "job-child", CheckpointID: "cp-child", Status: api.WorkerMergeStatusPending},
		}, func(id string) (resultlineage.Checkpoint, error) {
			return stored[id], nil
		})
		line, err := l.Of("job-child")
		if err != nil {
			t.Fatalf("Of(job-child): %v", err)
		}
		if line.Obstacle == nil || line.Obstacle.Block != resultlineage.BlockUnknown || line.Obstacle.CheckpointID != "cp-1" {
			t.Fatalf("contradicted publisher obstacle = %+v, want BlockUnknown for cp-1", line.Obstacle)
		}
	})

	t.Run("unclaimed_middle_checkpoint_marks_carrier_unread", func(t *testing.T) {
		stored := map[string]resultlineage.Checkpoint{
			"cp-base":   {Parents: nil},
			"cp-middle": {Parents: []string{"cp-base"}},
			"cp-child":  {Parents: []string{"cp-middle"}},
		}
		l := resultlineage.New([]resultlineage.Result{
			{JobID: "job-base", CheckpointID: "cp-base", Status: api.WorkerMergeStatusPending},
			{JobID: "job-other", CheckpointID: "cp-other", Status: api.WorkerMergeStatusPending},
			{JobID: "job-child", CheckpointID: "cp-child", Status: api.WorkerMergeStatusPending},
		}, func(id string) (resultlineage.Checkpoint, error) {
			return stored[id], nil
		})
		carriers, unread := l.CarriedBy("job-other")
		if len(carriers) != 0 || !slices.Contains(unread, "job-child") {
			t.Fatalf("CarriedBy(job-other) = carriers %v, unread %v, want unread containing job-child", carriers, unread)
		}
	})
}
