// Package resultlineage answers what a worker result carries besides its own
// changes. The parents recorded in its checkpoint decide it, and the merge
// status of each result it carries decides what has landed.
package resultlineage

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// ErrNotStored reports open changes that no checkpoint holds.
var ErrNotStored = errors.New("the result's changes are not stored")

// ErrUnaccounted reports a checkpoint that no result accounts for, so nobody
// can say whether its changes are still wanted.
var ErrUnaccounted = errors.New("a checkpoint belongs to no result")

// Result is one round's stored changes.
type Result struct {
	JobID string
	// WorkerID is empty for a job that runs no worker round.
	WorkerID string
	// CheckpointID is empty while the round has published nothing.
	CheckpointID string
	// StartsFrom is where a round without a checkpoint began.
	StartsFrom []string
	// Unread is why StartsFrom could not be read. It fails only the answers
	// that need it.
	Unread error
	Status api.WorkerMergeStatus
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
	// Unlanded lists the other results that land with this one, nearest first.
	Unlanded []Result
	// Checkpoints lists every carried checkpoint the project lacks, nearest
	// first. It already holds the rest of the recorded chain.
	Checkpoints []string
	// Obstacle is nil when the result can land with what it carries.
	Obstacle *Obstacle
}

// Lineage answers for the results of one session, read at one moment.
type Lineage struct {
	read      Read
	byJob     map[string]Result
	byPoint   map[string]string
	ambiguous map[string]bool
	order     []string
	recorded  map[string]Checkpoint
}

// New indexes results by job and by checkpoint. A checkpoint claimed by more
// than one result is treated as unaccounted rather than silently overwritten.
func New(results []Result, read Read) *Lineage {
	l := &Lineage{
		read: read, recorded: map[string]Checkpoint{},
		byJob: make(map[string]Result, len(results)), byPoint: make(map[string]string, len(results)),
	}
	for _, r := range results {
		l.byJob[r.JobID] = r
		l.order = append(l.order, r.JobID)
		if r.CheckpointID == "" {
			continue
		}
		if l.ambiguous[r.CheckpointID] {
			continue
		}
		if prev, exists := l.byPoint[r.CheckpointID]; exists && prev != r.JobID {
			if l.ambiguous == nil {
				l.ambiguous = make(map[string]bool)
			}
			l.ambiguous[r.CheckpointID] = true
			delete(l.byPoint, r.CheckpointID)
			continue
		}
		l.byPoint[r.CheckpointID] = r.JobID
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
	return l.walk(starts, jobID)
}

// Result returns jobID's result as it was read.
func (l *Lineage) Result(jobID string) (Result, bool) {
	r, ok := l.byJob[jobID]
	return r, ok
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

// Landings returns the unsettled landings that share changes with jobID's
// result: landings of what it carries, and of whatever carries any of the same.
// A landing whose lineage cannot be read counts, because it may.
func (l *Lineage) Landings(jobID string) ([]string, error) {
	r, err := l.result(jobID)
	if err != nil {
		return nil, err
	}
	// An unreadable result can still be rejected while nothing lands.
	if !slices.ContainsFunc(l.order, func(id string) bool { return l.byJob[id].Status == api.WorkerMergeStatusApplying }) {
		return nil, nil
	}
	starts, err := l.starts(r)
	if err != nil {
		return nil, err
	}
	shared := []string{jobID}
	err = l.visit(starts, func(_ string, carried Result, known bool) (step, error) {
		if known && carried.Status == api.WorkerMergeStatusMerged {
			return skipParents, nil
		}
		if known && carried.JobID != jobID {
			shared = append(shared, carried.JobID)
		}
		return toParents, nil
	})
	if err != nil {
		return nil, err
	}
	candidates := slices.Clone(shared[1:])
	carriers, unread := l.CarriedBy(shared...)
	for _, carrier := range carriers {
		candidates = append(candidates, carrier.JobID)
	}
	var found []string
	for _, id := range append(candidates, unread...) {
		if l.byJob[id].Status == api.WorkerMergeStatusApplying && !slices.Contains(found, id) {
			found = append(found, id)
		}
	}
	return found, nil
}

// BuildOn returns the newest checkpoint, from jobID's result down, that holds no
// rejected work. It is empty when the project already holds that point, or there
// is none. refused reports that jobID's own result was left out for that reason.
// A result whose changes no checkpoint holds is ErrNotStored, and a checkpoint of
// no result is ErrUnaccounted.
func (l *Lineage) BuildOn(jobID string) (point string, refused bool, err error) {
	r, err := l.result(jobID)
	if err != nil {
		return "", false, err
	}
	if r.CheckpointID != "" {
		return l.RestartPoint(r.CheckpointID)
	}
	if r.Status == "" || r.Status.IsInFlight() {
		return "", false, fmt.Errorf("%w: job %s", ErrNotStored, jobID)
	}
	point, err = l.wanted(r.StartsFrom, r.Unread)
	return point, r.Status.IsRefused(), err
}

// RestartPoint is BuildOn for a recorded checkpoint. refused reports that
// checkpointID holds rejected work.
func (l *Lineage) RestartPoint(checkpointID string) (point string, refused bool, err error) {
	if point, err = l.wanted([]string{checkpointID}, nil); err != nil {
		return "", false, err
	}
	line, err := l.walk([]string{checkpointID}, "")
	return point, line.Obstacle != nil && line.Obstacle.Block == BlockRefused, err
}

func (l *Lineage) wanted(starts []string, unread error) (string, error) {
	if unread != nil {
		return "", unread
	}
	found := ""
	err := l.visit(starts, func(checkpointID string, carried Result, known bool) (step, error) {
		if !known {
			return finish, fmt.Errorf("%w: %s", ErrUnaccounted, checkpointID)
		}
		if carried.Status.IsRefused() {
			return toParents, nil
		}
		if carried.Status == api.WorkerMergeStatusMerged {
			return finish, nil
		}
		line, err := l.walk([]string{checkpointID}, "")
		if err != nil {
			return finish, err
		}
		if line.Obstacle != nil && line.Obstacle.Block == BlockRefused {
			return toParents, nil
		}
		if line.Obstacle != nil && line.Obstacle.Block == BlockUnknown {
			return finish, fmt.Errorf("%w: %s", ErrUnaccounted, line.Obstacle.CheckpointID)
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

// ResultAt names the result a checkpoint belongs to: the one that settled on
// it, or the job whose own branch published it. A checkpoint claimed by more
// than one result, or contradicted by a job publisher, is unaccounted.
func (l *Lineage) ResultAt(checkpointID string) (Result, bool, error) {
	if l.ambiguous[checkpointID] {
		return Result{}, false, nil
	}
	recorded, err := l.checkpoint(checkpointID)
	if err != nil {
		return Result{}, false, err
	}
	if jobID, ok := l.byPoint[checkpointID]; ok {
		if recorded.Publisher != "" && recorded.Publisher != jobID {
			if _, namesAnotherJob := l.byJob[recorded.Publisher]; namesAnotherJob {
				return Result{}, false, nil
			}
		}
		return l.byJob[jobID], true, nil
	}
	r, ok := l.byJob[recorded.Publisher]
	return r, ok, nil
}

// walk collects what starts hold for self, whose own earlier checkpoints are
// part of its changes and never in its way.
func (l *Lineage) walk(starts []string, self string) (Line, error) {
	var line Line
	err := l.visit(starts, func(checkpointID string, carried Result, known bool) (step, error) {
		block := Block("")
		switch {
		case !known:
			block = BlockUnknown
		case carried.JobID == self:
			line.Checkpoints = append(line.Checkpoints, checkpointID)
		case carried.Status == api.WorkerMergeStatusMerged:
			return skipParents, nil
		case carried.Status == api.WorkerMergeStatusApplying:
			block = BlockLanding
		case carried.Status.IsRefused():
			block = BlockRefused
		case carried.Status == api.WorkerMergeStatusPending, carried.Status == api.WorkerMergeStatusRebasing:
			line.Checkpoints = append(line.Checkpoints, checkpointID)
			if !slices.ContainsFunc(line.Unlanded, func(r Result) bool { return r.JobID == carried.JobID }) {
				line.Unlanded = append(line.Unlanded, carried)
			}
		case carried.Status == api.WorkerMergeStatusAborted:
			// There is no result to settle, but what was built on it needs its content.
			line.Checkpoints = append(line.Checkpoints, checkpointID)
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

// yields reports that block is more final than o's: a rejection stays, a
// missing record may be found, and a landing settles by itself.
func (o *Obstacle) yields(block Block) bool {
	finality := []Block{BlockLanding, BlockUnknown, BlockRefused}
	return o == nil || slices.Index(finality, block) > slices.Index(finality, o.Block)
}

func (l *Lineage) holds(r Result, wanted func(Result) bool) (bool, error) {
	starts, err := l.starts(r)
	if err != nil {
		return false, err
	}
	found := false
	var unknown error
	err = l.visit(starts, func(checkpointID string, carried Result, known bool) (step, error) {
		if !known {
			if unknown == nil {
				unknown = fmt.Errorf("%w: %s", ErrUnaccounted, checkpointID)
			}
			return toParents, nil
		}
		if wanted(carried) {
			found = true
			return finish, nil
		}
		if carried.Status == api.WorkerMergeStatusMerged {
			return skipParents, nil
		}
		return toParents, nil
	})
	if err != nil {
		return false, err
	}
	if found {
		return true, nil
	}
	return false, unknown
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
		carried, known, err := l.ResultAt(id)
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
		return r.StartsFrom, r.Unread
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
