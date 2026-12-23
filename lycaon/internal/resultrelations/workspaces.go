package resultrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"time"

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

func (s space) originID() string {
	if s.BaselineID != "" {
		return s.BaselineID
	}
	return "origin:" + s.id
}

func (r reader) spaces(ctx context.Context) ([]space, error) {
	var lanes []workerrecords.Lane
	var results []workerrecords.LineageResult
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		if lanes, err = workerrecords.ReadLanesTx(ctx, tx, r.session, r.isWorker); err != nil || len(lanes) == 0 {
			return err
		}
		coordinator, err := workerrecords.CoordinatorSessionTx(ctx, tx, r.session, r.isWorker)
		if err != nil {
			return err
		}
		results, err = workerrecords.ReadLineageResultsTx(ctx, tx, coordinator)
		return err
	})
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

func (r reader) workspaces(ctx context.Context) ([]recordrelations.WorkspacesRow, error) {
	spaces, err := r.spaces(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.WorkspacesRow, 0, len(spaces)+1)
	// Coordinators work in the project, and so does a worker with no lane.
	if !r.isWorker || len(spaces) == 0 {
		row, err := r.projectWorkspace(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	for _, s := range spaces {
		seq, err := createdSeq(s.PreparedAt)
		if err != nil {
			return nil, err
		}
		kind := KindWorker
		if s.base != nil {
			kind = KindStacked
		}
		state, restorable := r.laneState(s.Lane)
		out = append(out, recordrelations.WorkspacesRow{
			WorkspaceId: s.id, TaskId: stringPtr(s.JobID), Kind: kind, State: state,
			Restorable: flag(restorable), OriginId: stringPtr(s.originID()), CreatedSeq: seq,
		})
	}
	return out, nil
}

func (r reader) projectWorkspace(ctx context.Context) (recordrelations.WorkspacesRow, error) {
	var projectID, createdAt string
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT project_id, created_at FROM sessions WHERE id = ?`, r.session).Scan(&projectID, &createdAt)
	})
	if err != nil {
		return recordrelations.WorkspacesRow{}, fmt.Errorf("read the session's project: %w", err)
	}
	seq, err := createdSeq(createdAt)
	if err != nil {
		return recordrelations.WorkspacesRow{}, err
	}
	state := StateLive
	for _, root := range r.src.Roots(ctx, &api.WorkerTask{ProjectID: projectID}) {
		if _, err := os.Stat(root.Path); err != nil {
			state = string(workerworkspace.StateGone)
		}
	}
	return recordrelations.WorkspacesRow{WorkspaceId: "project:" + projectID, Kind: KindProject, State: state, CreatedSeq: seq}, nil
}

func (r reader) laneState(l workerrecords.Lane) (state string, restorable bool) {
	latest, _ := r.src.Tasks.Get(l.LatestJobID)
	binding, ok := r.src.Tasks.Get(l.JobID)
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
	return state, worker.BranchRecoverable(binding)
}

func (r reader) workspaceOrigins(ctx context.Context) ([]recordrelations.WorkspaceOriginsRow, error) {
	spaces, err := r.spaces(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.WorkspaceOriginsRow, 0, len(spaces))
	for _, s := range spaces {
		row := recordrelations.WorkspaceOriginsRow{
			OriginId: s.originID(), TaskId: stringPtr(s.JobID), Kind: OriginSnapshot, ManifestDigest: stringPtr(s.BaselineSHA256),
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

func (r reader) includedResults(ctx context.Context) ([]recordrelations.IncludedResultsRow, error) {
	spaces, err := r.spaces(ctx)
	if err != nil {
		return nil, err
	}
	var out []recordrelations.IncludedResultsRow
	for _, s := range spaces {
		out = append(out, s.included...)
	}
	return out, nil
}

// createdSeq orders workspaces by when they were prepared, the same for every reader.
func createdSeq(at string) (int64, error) {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return 0, fmt.Errorf("workspace preparation time: %w", err)
	}
	return t.UnixNano(), nil
}
