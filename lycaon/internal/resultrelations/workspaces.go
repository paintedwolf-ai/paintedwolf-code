package resultrelations

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Closed values of the workspace relations.
const (
	KindProject = "project"
	KindWorker  = "worker"
	KindStacked = "stacked"

	StateLive = "live"

	OriginSnapshot = "project_snapshot"
	OriginResult   = "result"

	IncludedDirect     = "direct"
	IncludedTransitive = "transitive"
	IncludedPromoted   = "promoted"
)

// space is a workspace with what it was prepared from.
type space struct {
	workerrecords.Lane
	id       string
	base     *workerrecords.LineageResult
	included []recordrelations.IncludedResultsRow
}

// workspaceID names one preparation of a worker's lane. A refreshed or reset
// lane is another workspace, so what a workspace contains never changes.
func workspaceID(l workerrecords.Lane) string {
	return l.WorkerID + "." + strconv.FormatInt(l.Generation, 10)
}

// originID names what one preparation started from, so no two workspaces share one.
func (s space) originID() string { return "origin:" + s.id }

func (r reader) spaces(ctx context.Context, asked filter) ([]space, error) {
	lanes, err := workerrecords.ReadLanesTx(ctx, r.tx, r.session, r.isWorker)
	lanes = slices.DeleteFunc(lanes, func(l workerrecords.Lane) bool { return !asked.wants(workspaceID(l)) })
	if err != nil || len(lanes) == 0 {
		return nil, err
	}
	coordinator, err := workerrecords.CoordinatorSessionTx(ctx, r.tx, r.session, r.isWorker)
	if err != nil {
		return nil, err
	}
	results, err := workerrecords.ReadLineageResultsTx(ctx, r.tx, coordinator)
	if err != nil {
		return nil, err
	}
	byCheckpoint := map[string]*workerrecords.LineageResult{}
	for i := range results {
		res := &results[i]
		for _, id := range []string{res.CheckpointID, workspace.SealedCheckpointID(res.OverlayID)} {
			if _, known := byCheckpoint[id]; id != "" && res.OverlayID+res.CheckpointID != "" && !known {
				byCheckpoint[id] = res
			}
		}
	}
	out := make([]space, 0, len(lanes))
	for _, lane := range lanes {
		s := space{Lane: lane, id: workspaceID(lane)}
		if err := s.trace(results, byCheckpoint); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// trace records what the workspace was prepared from: the checkpoints it was
// stacked on, and the results the project already held. It follows recorded
// lineage only; matching bytes establish nothing.
func (s *space) trace(results []workerrecords.LineageResult, byCheckpoint map[string]*workerrecords.LineageResult) error {
	parents, ancestors, err := workspace.BranchLineage(s.Root)
	if errors.Is(err, fs.ErrNotExist) {
		// The branch and its record were reclaimed; its state says so.
		return nil
	}
	if err != nil {
		return fmt.Errorf("read what workspace %s was prepared from: %w", s.id, err)
	}
	add := func(res *workerrecords.LineageResult, how string) {
		if !slices.ContainsFunc(s.included, func(row recordrelations.IncludedResultsRow) bool { return row.ResultRef == res.ResultID }) {
			s.included = append(s.included, recordrelations.IncludedResultsRow{
				WorkspaceId: s.id, ResultRef: res.ResultID, TaskId: stringPtr(res.JobID), How: how,
			})
		}
	}
	for _, id := range parents {
		if res := byCheckpoint[id]; res != nil {
			if s.base == nil {
				s.base = res
			}
			add(res, IncludedDirect)
		}
	}
	for _, id := range ancestors {
		if res := byCheckpoint[id]; res != nil {
			add(res, IncludedTransitive)
		}
	}
	for i := range results {
		if res := &results[i]; res.LandedAt != "" && res.LandedAt <= s.PreparedAt {
			add(res, IncludedPromoted)
		}
	}
	return nil
}

func (r reader) workspaces(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkspacesRow, error) {
	asked := filterOn(req, "workspace_id")
	spaces, err := r.spaces(ctx, asked)
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.WorkspacesRow, 0, len(spaces)+1)
	// Coordinators work in the project, and so does a worker with no lane.
	if !r.isWorker || len(spaces) == 0 && !asked.set {
		row, err := r.projectWorkspace(ctx)
		if err != nil {
			return nil, err
		}
		if asked.wants(row.WorkspaceId) {
			out = append(out, row)
		}
	}
	for _, s := range spaces {
		kind := KindWorker
		if s.base != nil {
			kind = KindStacked
		}
		state, restorable, err := r.laneState(ctx, s.Lane)
		if err != nil {
			return nil, err
		}
		out = append(out, recordrelations.WorkspacesRow{
			WorkspaceId: s.id, TaskId: stringPtr(s.JobID), Kind: kind, State: state,
			Restorable: flag(restorable), OriginId: stringPtr(s.originID()), CreatedAt: stringPtr(s.PreparedAt),
		})
	}
	return out, nil
}

func (r reader) projectWorkspace(ctx context.Context) (recordrelations.WorkspacesRow, error) {
	var projectID string
	err := r.tx.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, r.session).Scan(&projectID)
	if err != nil {
		return recordrelations.WorkspacesRow{}, fmt.Errorf("read the session's project: %w", err)
	}
	state := StateLive
	for _, root := range r.src.Roots(ctx, &api.WorkerTask{ProjectID: projectID}) {
		if _, err := os.Stat(root.Path); err != nil {
			state = string(workerworkspace.StateGone)
		}
	}
	return recordrelations.WorkspacesRow{WorkspaceId: "project:" + projectID, Kind: KindProject, State: state}, nil
}

func (r reader) laneState(ctx context.Context, l workerrecords.Lane) (state string, restorable bool, err error) {
	latest, _, err := r.tasks.ReadTask(ctx, l.LatestJobID)
	if err != nil {
		return "", false, fmt.Errorf("read job %s: %w", l.LatestJobID, err)
	}
	binding, ok, err := r.tasks.ReadTask(ctx, l.JobID)
	if err != nil {
		return "", false, fmt.Errorf("read job %s: %w", l.JobID, err)
	}
	if ok && binding != nil {
		at := *binding
		at.WorkspaceRoot = l.Root
		binding = &at
	}
	found := workerworkspace.LaneState(latest, binding, l.Root, func(root string) bool {
		return workspace.BranchVolumeAvailable(root) == nil
	})
	state = string(found)
	if found == workerworkspace.StateReady {
		state = StateLive
	}
	return state, worker.BranchRecoverable(binding), nil
}

func (r reader) workspaceOrigins(ctx context.Context, _ recordrelations.Request) ([]recordrelations.WorkspaceOriginsRow, error) {
	spaces, err := r.spaces(ctx, filter{})
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.WorkspaceOriginsRow, 0, len(spaces))
	for _, s := range spaces {
		row := recordrelations.WorkspaceOriginsRow{
			OriginId: s.originID(), TaskId: stringPtr(s.JobID), Kind: OriginSnapshot,
		}
		if s.base != nil {
			row.Kind, row.ResultRef = OriginResult, stringPtr(s.base.ResultID)
		}
		if roots, err := workspace.LoadBranchRoots(s.Root); err == nil {
			ids := make([]string, 0, len(roots))
			for _, root := range roots {
				ids = append(ids, root.ID)
			}
			if row.RootIds, err = jsonList(ids); err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (r reader) includedResults(ctx context.Context, req recordrelations.Request) ([]recordrelations.IncludedResultsRow, error) {
	spaces, err := r.spaces(ctx, filterOn(req, "workspace_id"))
	if err != nil {
		return nil, err
	}
	var out []recordrelations.IncludedResultsRow
	for _, s := range spaces {
		out = append(out, s.included...)
	}
	return out, nil
}
