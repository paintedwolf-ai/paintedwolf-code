// Package resultlineage answers what a worker result carries besides its own
// changes. The parents recorded in its checkpoint decide it, and the merge
// status of each result it carries decides what has landed.
package resultlineage

import (
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// Result is one round's stored changes.
type Result struct {
	JobID string
	// WorkerID is empty for a job that runs no worker round.
	WorkerID string
	// CheckpointID is empty while the round has published nothing.
	CheckpointID string
	// StartsFrom is where a round without a checkpoint began.
	StartsFrom []string
	Status     api.WorkerMergeStatus
}

// Checkpoint is what a checkpoint records about itself.
type Checkpoint struct {
	Parents []string
	// Publisher names the branch it was published from: the job itself when the
	// job has its own branch, else a worker's lane.
	Publisher string
}

// Read loads a checkpoint's record.
type Read func(checkpointID string) (Checkpoint, error)

// Block is why a result cannot land with what it carries.
type Block string

const (
	// BlockRefused means it carries changes that were rejected.
	BlockRefused Block = "refused"
	// BlockLanding means the landing of something it carries has not settled.
	BlockLanding Block = "landing"
	// BlockUnknown means it carries a checkpoint that no result accounts for.
	BlockUnknown Block = "unknown"
)

// Obstacle names the nearest carried thing that blocks a landing.
type Obstacle struct {
	Block        Block
	JobID        string
	CheckpointID string
}

// Line is what a result carries that the project does not hold.
type Line struct {
	// Unlanded lists the carried results that land with this one, nearest first.
	// Every other checkpoint in the recorded chain is in the project already.
	Unlanded []Result
	// Obstacle is nil when the result can land with what it carries.
	Obstacle *Obstacle
}

// Lineage answers for the results of one session, read at one moment.
type Lineage struct {
	read     Read
	byJob    map[string]Result
	byPoint  map[string]string
	order    []string
	recorded map[string]Checkpoint
}

// New indexes results by job and by checkpoint.
func New(results []Result, read Read) *Lineage {
	l := &Lineage{
		read: read, recorded: map[string]Checkpoint{},
		byJob: make(map[string]Result, len(results)), byPoint: make(map[string]string, len(results)),
	}
	for _, r := range results {
		l.byJob[r.JobID] = r
		l.order = append(l.order, r.JobID)
		if r.CheckpointID != "" {
			l.byPoint[r.CheckpointID] = r.JobID
		}
	}
	return l
}

// Of returns what jobID carries. An error means a recorded start could not be read.
func (l *Lineage) Of(jobID string) (Line, error) {
	r, err := l.result(jobID)
	if err != nil {
		return Line{}, err
	}
	starts, err := l.starts(r)
	if err != nil {
		return Line{}, err
	}
	return l.walk(starts)
}

// Landed returns the lineage as it reads once jobIDs are in the project.
func (l *Lineage) Landed(jobIDs ...string) *Lineage {
	after := *l
	after.byJob = maps.Clone(l.byJob)
	for _, id := range jobIDs {
		r := after.byJob[id]
		r.Status = api.WorkerMergeStatusMerged
		after.byJob[id] = r
	}
	return &after
}

// CarriedBy returns the live results that carry any of jobIDs, and those whose
// lineage could not be read.
func (l *Lineage) CarriedBy(jobIDs ...string) (carriers []Result, unread []string) {
	for _, id := range l.order {
		r := l.byJob[id]
		if slices.Contains(jobIDs, id) || !live(r.Status) {
			continue
		}
		holds, err := l.holds(r, func(carried Result) bool { return slices.Contains(jobIDs, carried.JobID) })
		switch {
		case err != nil:
			unread = append(unread, id)
		case holds:
			carriers = append(carriers, r)
		}
	}
	return carriers, unread
}

// Landings returns the unsettled landings that jobID shares changes with: those
// it carries, and those that carry it.
func (l *Lineage) Landings(jobID string) ([]string, error) {
	r, err := l.result(jobID)
	if err != nil {
		return nil, err
	}
	starts, err := l.starts(r)
	if err != nil {
		return nil, err
	}
	var found []string
	err = l.visit(starts, func(_ string, carried Result, known bool) (step, error) {
		if known && carried.Status == api.WorkerMergeStatusMerged {
			return skipParents, nil
		}
		if known && carried.Status == api.WorkerMergeStatusApplying {
			found = append(found, carried.JobID)
		}
		return toParents, nil
	})
	carriers, _ := l.CarriedBy(jobID)
	for _, carrier := range carriers {
		if carrier.Status == api.WorkerMergeStatusApplying {
			found = append(found, carrier.JobID)
		}
	}
	return found, err
}

// BuildOn returns the newest checkpoint, from jobID's result down, that holds no
// rejected work. It is empty when the project already holds that point, or there
// is none.
func (l *Lineage) BuildOn(jobID string) (string, error) {
	r, err := l.result(jobID)
	if err != nil {
		return "", err
	}
	if r.CheckpointID == "" {
		return l.wanted(r.StartsFrom)
	}
	return l.wanted([]string{r.CheckpointID})
}

// RestartPoint is BuildOn for a recorded checkpoint. refused reports that
// checkpointID itself cannot be built on.
func (l *Lineage) RestartPoint(checkpointID string) (point string, refused bool, err error) {
	if point, err = l.wanted([]string{checkpointID}); err != nil {
		return "", false, err
	}
	if point != "" {
		return point, point != checkpointID, nil
	}
	carried, known, err := l.resultAt(checkpointID)
	return "", !known || carried.Status != api.WorkerMergeStatusMerged, err
}

func (l *Lineage) wanted(starts []string) (string, error) {
	found := ""
	err := l.visit(starts, func(checkpointID string, carried Result, known bool) (step, error) {
		if !known || carried.Status.IsRefused() {
			return toParents, nil
		}
		if carried.Status == api.WorkerMergeStatusMerged {
			return finish, nil
		}
		line, err := l.walk([]string{checkpointID})
		if err != nil {
			return finish, err
		}
		if line.Obstacle != nil && line.Obstacle.Block != BlockLanding {
			return toParents, nil
		}
		found = checkpointID
		return finish, nil
	})
	return found, err
}

func (l *Lineage) result(jobID string) (Result, error) {
	r, ok := l.byJob[jobID]
	if !ok {
		return Result{}, fmt.Errorf("result lineage: no result for job %q", jobID)
	}
	return r, nil
}

// resultAt names the result a checkpoint belongs to: the one that settled on
// it, or the job whose own branch published it.
func (l *Lineage) resultAt(checkpointID string) (Result, bool, error) {
	if jobID, ok := l.byPoint[checkpointID]; ok {
		return l.byJob[jobID], true, nil
	}
	recorded, err := l.checkpoint(checkpointID)
	if err != nil {
		return Result{}, false, err
	}
	r, ok := l.byJob[recorded.Publisher]
	return r, ok, nil
}

func (l *Lineage) walk(starts []string) (Line, error) {
	var line Line
	err := l.visit(starts, func(checkpointID string, carried Result, known bool) (step, error) {
		block := Block("")
		switch {
		case !known:
			block = BlockUnknown
		case carried.Status == api.WorkerMergeStatusMerged:
			return skipParents, nil
		case carried.Status == api.WorkerMergeStatusApplying:
			block = BlockLanding
		case carried.Status.IsRefused():
			block = BlockRefused
		case carried.Status == api.WorkerMergeStatusPending, carried.Status == api.WorkerMergeStatusRebasing:
			line.Unlanded = append(line.Unlanded, carried)
		case carried.Status == api.WorkerMergeStatusAborted:
			// An aborted round changed nothing, so only what it began from counts.
		default:
			block = BlockUnknown
		}
		if block != "" && line.Obstacle.yields(block) {
			line.Obstacle = &Obstacle{Block: block, JobID: carried.JobID, CheckpointID: checkpointID}
		}
		return toParents, nil
	})
	return line, err
}

// yields reports that block says more than o: only an unsettled landing can
// still resolve by itself, so anything else replaces it.
func (o *Obstacle) yields(block Block) bool {
	return o == nil || o.Block == BlockLanding && block != BlockLanding
}

func (l *Lineage) holds(r Result, wanted func(Result) bool) (bool, error) {
	starts, err := l.starts(r)
	if err != nil {
		return false, err
	}
	found := false
	err = l.visit(starts, func(_ string, carried Result, known bool) (step, error) {
		if known && wanted(carried) {
			found = true
			return finish, nil
		}
		if known && carried.Status == api.WorkerMergeStatusMerged {
			return skipParents, nil
		}
		return toParents, nil
	})
	return found, err
}

// step is where a walk goes after a checkpoint.
type step int

const (
	toParents step = iota
	skipParents
	finish
)

// visit walks recorded starts, nearest first and each once. fn gets the result
// that published the checkpoint, and false when none did.
func (l *Lineage) visit(starts []string, fn func(checkpointID string, carried Result, known bool) (step, error)) error {
	seen := map[string]bool{}
	queue := slices.Clone(starts)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		carried, known, err := l.resultAt(id)
		if err != nil {
			return err
		}
		then, err := fn(id, carried, known)
		if err != nil || then == finish {
			return err
		}
		if then == skipParents {
			continue
		}
		recorded, err := l.checkpoint(id)
		if err != nil {
			return err
		}
		queue = append(queue, recorded.Parents...)
	}
	return nil
}

func (l *Lineage) starts(r Result) ([]string, error) {
	if r.CheckpointID == "" {
		return r.StartsFrom, nil
	}
	recorded, err := l.checkpoint(r.CheckpointID)
	return recorded.Parents, err
}

func (l *Lineage) checkpoint(checkpointID string) (Checkpoint, error) {
	if recorded, ok := l.recorded[checkpointID]; ok {
		return recorded, nil
	}
	recorded, err := l.read(checkpointID)
	if err != nil {
		return Checkpoint{}, fmt.Errorf("read what checkpoint %s began from: %w", checkpointID, err)
	}
	l.recorded[checkpointID] = recorded
	return recorded, nil
}

// live reports a result whose changes may still land, or that is still being made.
func live(status api.WorkerMergeStatus) bool {
	return status == "" || status.IsInFlight()
}
