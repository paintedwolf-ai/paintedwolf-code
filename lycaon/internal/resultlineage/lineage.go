// Package resultlineage answers what a worker result carries besides its own
// changes. The parents recorded in its checkpoint decide it, and the merge
// status of each result it carries decides what has landed.
package resultlineage

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// Result is one round's stored changes.
type Result struct {
	JobID string
	// CheckpointID is empty while the round has published nothing.
	CheckpointID string
	// StartsFrom is where a round without a checkpoint began.
	StartsFrom []string
	Status     api.WorkerMergeStatus
}

// Parents reads the checkpoints recorded as the start of checkpointID.
type Parents func(checkpointID string) ([]string, error)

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
	parents  Parents
	byJob    map[string]Result
	byPoint  map[string]Result
	order    []string
	recorded map[string][]string
}

// New indexes results by job and by checkpoint.
func New(results []Result, parents Parents) *Lineage {
	l := &Lineage{
		parents: parents, recorded: map[string][]string{},
		byJob: make(map[string]Result, len(results)), byPoint: make(map[string]Result, len(results)),
	}
	for _, r := range results {
		l.byJob[r.JobID] = r
		l.order = append(l.order, r.JobID)
		if r.CheckpointID != "" {
			l.byPoint[r.CheckpointID] = r
		}
	}
	return l
}

// Of returns what jobID carries. An error means a recorded start could not be read.
func (l *Lineage) Of(jobID string) (Line, error) {
	r, ok := l.byJob[jobID]
	if !ok {
		return Line{}, fmt.Errorf("result lineage: no result for job %q", jobID)
	}
	starts, err := l.starts(r)
	if err != nil {
		return Line{}, err
	}
	return l.walk(starts)
}

// CarriedBy returns the live results that carry jobID, and those whose
// lineage could not be read.
func (l *Lineage) CarriedBy(jobID string) (carriers, unread []string) {
	for _, id := range l.order {
		if id == jobID || !live(l.byJob[id].Status) {
			continue
		}
		holds, err := l.holds(id, jobID)
		switch {
		case err != nil:
			unread = append(unread, id)
		case holds:
			carriers = append(carriers, id)
		}
	}
	return carriers, unread
}

// RestartPoint returns the newest checkpoint jobID was built on that can still
// land. It is empty when the project already holds that point, or there is none.
func (l *Lineage) RestartPoint(jobID string) (string, error) {
	r, ok := l.byJob[jobID]
	if !ok {
		return "", fmt.Errorf("result lineage: no result for job %q", jobID)
	}
	starts, err := l.starts(r)
	if err != nil {
		return "", err
	}
	found := ""
	err = l.visit(starts, func(checkpointID string, carried Result, known bool) (step, error) {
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

func (l *Lineage) holds(jobID, carriedJobID string) (bool, error) {
	starts, err := l.starts(l.byJob[jobID])
	if err != nil {
		return false, err
	}
	found := false
	err = l.visit(starts, func(_ string, carried Result, known bool) (step, error) {
		if known && carried.JobID == carriedJobID {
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
		carried, known := l.byPoint[id]
		then, err := fn(id, carried, known)
		if err != nil || then == finish {
			return err
		}
		if then == skipParents {
			continue
		}
		next, err := l.recordedParents(id)
		if err != nil {
			return err
		}
		queue = append(queue, next...)
	}
	return nil
}

func (l *Lineage) starts(r Result) ([]string, error) {
	if r.CheckpointID == "" {
		return r.StartsFrom, nil
	}
	return l.recordedParents(r.CheckpointID)
}

func (l *Lineage) recordedParents(checkpointID string) ([]string, error) {
	if ids, ok := l.recorded[checkpointID]; ok {
		return ids, nil
	}
	ids, err := l.parents(checkpointID)
	if err != nil {
		return nil, fmt.Errorf("read what checkpoint %s began from: %w", checkpointID, err)
	}
	l.recorded[checkpointID] = ids
	return ids, nil
}

// live reports a result whose changes may still land, or that is still being made.
func live(status api.WorkerMergeStatus) bool {
	return status == "" || status.IsInFlight()
}
