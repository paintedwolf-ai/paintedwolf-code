package resultrelations

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
)

// chat is the coordinator's results as one statement sees them.
type chat struct {
	coordinator string
	lineage     *resultlineage.Lineage
	// results are in the order they were recorded, and byJob finds one of them.
	results []workerrecords.LineageResult
	byJob   map[string]workerrecords.LineageResult
}

// chat reads the results of the chat the actor works in. It is empty for an
// actor of no chat.
func (r reader) chat(ctx context.Context) (chat, error) {
	coordinator, err := workerrecords.CoordinatorSessionTx(ctx, r.tx, r.session, r.isWorker)
	if err != nil || coordinator == "" {
		return chat{}, err
	}
	project, err := r.projectOf(ctx, coordinator)
	if err != nil {
		return chat{}, err
	}
	c := chat{coordinator: coordinator, byJob: map[string]workerrecords.LineageResult{}}
	if c.lineage, err = r.src.Lineage(ctx, r.tx, project, coordinator); err != nil {
		return chat{}, err
	}
	if c.results, err = workerrecords.ReadLineageResultsTx(ctx, r.tx, coordinator); err != nil {
		return chat{}, err
	}
	for _, res := range c.results {
		c.byJob[res.JobID] = res
	}
	return c, nil
}

func (r reader) projectOf(ctx context.Context, sessionID string) (string, error) {
	var project string
	if err := r.tx.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, sessionID).Scan(&project); err != nil {
		return "", fmt.Errorf("read the session's project: %w", err)
	}
	return project, nil
}

// lineOf is what a workspace was prepared from.
type lineOf struct {
	// results are nearest first.
	results []workerrecords.LineageResult
	// whole is false when a record of it could not be read, and nearest when
	// that hides which result is the first.
	whole, nearest bool
}

// preparedFrom names the results a branch was prepared from. The record lies
// beside the branch, so one that is not there says nothing about its origin.
func (c chat) preparedFrom(ctx context.Context, branchRoot string) lineOf {
	origin, err := workspace.ReadBranchOrigin(branchRoot)
	if err != nil {
		slog.WarnContext(ctx, "read what a workspace was prepared from", "branch", branchRoot, "error", err)
		return lineOf{}
	}
	out := lineOf{whole: true, nearest: true}
	named := map[string]bool{}
	for _, checkpointID := range origin.Chain {
		at, ok, err := c.lineage.ResultAt(checkpointID)
		if err != nil {
			slog.WarnContext(ctx, "read a result a workspace was prepared from", "checkpoint_id", checkpointID, "error", err)
			out.whole, out.nearest = false, out.nearest && len(out.results) > 0
			continue
		}
		if res, recorded := c.byJob[at.JobID]; ok && recorded && !named[at.JobID] {
			named[at.JobID] = true
			out.results = append(out.results, res)
		}
	}
	return out
}

// sight is which results the actor may name: a coordinator every one, a worker
// its own, those they carry, and those its workspace was prepared from. Of any
// other result a worker learns only that it exists.
type sight struct {
	all        bool
	own, named map[string]bool
}

func (s sight) owns(resultID string) bool  { return s.all || s.own[resultID] }
func (s sight) names(resultID string) bool { return s.owns(resultID) || s.named[resultID] }

func (r reader) sight(ctx context.Context, c chat) (sight, error) {
	if !r.isWorker {
		return sight{all: true}, nil
	}
	s := sight{own: map[string]bool{}, named: map[string]bool{}}
	results, err := r.results(ctx, filter{})
	if err != nil {
		return sight{}, err
	}
	for _, res := range results {
		s.own[res.ResultID] = true
		line, err := c.lineage.Of(res.JobID)
		if err != nil {
			// What it carries stays unnamed; its own row says it is unreadable.
			continue
		}
		for _, carried := range line.Unlanded {
			s.named[c.byJob[carried.JobID].ResultID] = true
		}
	}
	lanes, err := workerrecords.ReadLanesTx(ctx, r.tx, r.session, true)
	if err != nil {
		return sight{}, err
	}
	for _, lane := range lanes {
		for _, res := range c.preparedFrom(ctx, lane.Root).results {
			s.named[res.ResultID] = true
		}
	}
	return s, nil
}

// list names results for the actor. It is nil when one of them is a result the
// actor may not name.
func (s sight) list(resultIDs []string) (*string, error) {
	for _, id := range resultIDs {
		if !s.names(id) {
			return nil, nil
		}
	}
	return jsonList(resultIDs)
}
