package resultrelations

import (
	"context"
	"fmt"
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
	id string
	// from is the results it was stacked on, nearest first.
	from []workerrecords.LineageResult
	// whole is false when a record of what it was prepared from could not be read.
	whole bool
}

// workspaceID names one preparation of a worker's lane. A refreshed or reset
// lane is another workspace, so what a workspace contains never changes.
func workspaceID(l workerrecords.Lane) string {
	return l.WorkerID + "." + strconv.FormatInt(l.Generation, 10)
}

// originID names what one preparation started from, so no two workspaces share one.
func (s space) originID() string { return "origin:" + s.id }

func (r reader) spaces(ctx context.Context, asked filter) (chat, []space, error) {
	lanes, err := workerrecords.ReadLanesTx(ctx, r.tx, r.session, r.isWorker)
	lanes = slices.DeleteFunc(lanes, func(l workerrecords.Lane) bool { return !asked.wants(workspaceID(l)) })
	if err != nil || len(lanes) == 0 {
		return chat{}, nil, err
	}
	c, err := r.chat(ctx)
	if err != nil {
		return chat{}, nil, err
	}
	out := make([]space, 0, len(lanes))
	for _, lane := range lanes {
		s := space{Lane: lane, id: workspaceID(lane)}
		s.from, s.whole = c.preparedFrom(ctx, lane.Root)
		out = append(out, s)
	}
	return c, out, nil
}

// untraced marks the workspaces whose origin could not be read in full.
func untraced(spaces []space) (gaps []recordrelations.Incomplete) {
	for _, s := range spaces {
		if !s.whole {
			gaps = append(gaps, unlisted(s.id, 1))
		}
	}
	return gaps
}

func (r reader) workspaces(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkspacesRow, []recordrelations.Incomplete, error) {
	asked := filterOn(req, "workspace_id")
	_, spaces, err := r.spaces(ctx, asked)
	if err != nil {
		return nil, nil, err
	}
	out := make([]recordrelations.WorkspacesRow, 0, len(spaces)+1)
	// Coordinators work in the project, and so does a worker with no lane.
	if !r.isWorker || len(spaces) == 0 && !asked.set {
		row, err := r.projectWorkspace(ctx)
		if err != nil {
			return nil, nil, err
		}
		if asked.wants(row.WorkspaceId) {
			out = append(out, row)
		}
	}
	for _, s := range spaces {
		kind := KindWorker
		if len(s.from) > 0 {
			kind = KindStacked
		}
		state, restorable, err := r.laneState(ctx, s.Lane)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, recordrelations.WorkspacesRow{
			WorkspaceId: s.id, TaskId: stringPtr(s.JobID), Kind: kind, State: state,
			Restorable: flag(restorable), OriginId: stringPtr(s.originID()), CreatedAt: stringPtr(s.PreparedAt),
		})
	}
	return out, untraced(spaces), nil
}

func (r reader) projectWorkspace(ctx context.Context) (recordrelations.WorkspacesRow, error) {
	projectID, err := r.projectOf(ctx, r.session)
	if err != nil {
		return recordrelations.WorkspacesRow{}, err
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

func (r reader) workspaceOrigins(ctx context.Context, _ recordrelations.Request) ([]recordrelations.WorkspaceOriginsRow, []recordrelations.Incomplete, error) {
	_, spaces, err := r.spaces(ctx, filter{})
	if err != nil {
		return nil, nil, err
	}
	out := make([]recordrelations.WorkspaceOriginsRow, 0, len(spaces))
	for _, s := range spaces {
		row := recordrelations.WorkspaceOriginsRow{
			OriginId: s.originID(), TaskId: stringPtr(s.JobID), Kind: OriginSnapshot,
		}
		if len(s.from) > 0 {
			row.Kind, row.ResultRef = OriginResult, stringPtr(s.from[0].ResultID)
		}
		if roots, err := workspace.LoadBranchRoots(s.Root); err == nil {
			ids := make([]string, 0, len(roots))
			for _, root := range roots {
				ids = append(ids, root.ID)
			}
			if row.RootIds, err = jsonList(ids); err != nil {
				return nil, nil, err
			}
		}
		out = append(out, row)
	}
	return out, untraced(spaces), nil
}

// includedResults lists the results a workspace was stacked on, and those the
// project already held when it was prepared. It follows recorded lineage only;
// matching bytes establish nothing.
func (r reader) includedResults(ctx context.Context, req recordrelations.Request) (out []recordrelations.IncludedResultsRow, gaps []recordrelations.Incomplete, err error) {
	c, spaces, err := r.spaces(ctx, filterOn(req, "workspace_id"))
	if err != nil || len(spaces) == 0 {
		return nil, nil, err
	}
	seen, err := r.sight(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	hidden := 0
	for _, s := range spaces {
		listed := map[string]bool{}
		add := func(res workerrecords.LineageResult, how string) {
			if listed[res.ResultID] {
				return
			}
			listed[res.ResultID] = true
			if !seen.names(res.ResultID) {
				hidden++
				return
			}
			out = append(out, recordrelations.IncludedResultsRow{
				WorkspaceId: s.id, ResultRef: res.ResultID, TaskId: stringPtr(res.JobID), How: how,
			})
		}
		for i, res := range s.from {
			if i == 0 {
				add(res, IncludedDirect)
			} else {
				add(res, IncludedTransitive)
			}
		}
		for _, res := range c.results {
			if res.LandedAt != "" && res.LandedAt <= s.PreparedAt {
				add(res, IncludedPromoted)
			}
		}
	}
	gaps = untraced(spaces)
	if hidden > 0 {
		gaps = append(gaps, unlisted("", hidden))
	}
	return out, gaps, nil
}
