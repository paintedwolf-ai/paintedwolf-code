package resultrelations

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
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
	// Unknown is a kind, state or step the host could not read.
	Unknown = "unknown"

	OriginSnapshot = "project_snapshot"
	OriginResult   = "result"

	IncludedDirect     = "direct"
	IncludedTransitive = "transitive"
	IncludedPromoted   = "promoted"
)

// space is a workspace with what it was prepared from.
type space struct {
	workerrecords.Lane
	id   string
	from lineOf
}

// kind is stacked for a workspace known to be stacked on a result, plain for
// one known to be stacked on none.
func (s space) kind(stacked, plain string) string {
	switch {
	case len(s.from.results) > 0:
		return stacked
	case s.from.whole:
		return plain
	}
	return Unknown
}

// workspaceID names one preparation of a worker's lane. A refreshed or reset
// lane is another workspace, so what a workspace contains never changes.
func workspaceID(l workerrecords.Lane) string {
	return l.WorkerID + "." + strconv.FormatInt(l.Generation, 10)
}

// originID names what one preparation started from, so no two workspaces share one.
func (s space) originID() string { return "origin:" + s.id }

// lanes are the workspaces of the actor's workers, or a worker's own.
func (r reader) lanes(ctx context.Context) ([]workerrecords.Lane, error) {
	return workerrecords.ReadLanesTx(ctx, r.tx, r.session, r.isWorker)
}

// spaces traces the lanes a statement asks for.
func (r reader) spaces(ctx context.Context, lanes []workerrecords.Lane, asked filter) (chat, []space, error) {
	lanes = slices.DeleteFunc(slices.Clone(lanes), func(l workerrecords.Lane) bool { return !asked.wants(workspaceID(l)) })
	if len(lanes) == 0 {
		return chat{}, nil, nil
	}
	c, err := r.chat(ctx)
	if err != nil {
		return chat{}, nil, err
	}
	out := make([]space, 0, len(lanes))
	for _, lane := range lanes {
		s := space{Lane: lane, id: workspaceID(lane)}
		s.from = c.preparedFrom(ctx, lane.Root)
		out = append(out, s)
	}
	return c, out, nil
}

// untraced marks the workspaces whose origin could not be read in full.
func untraced(spaces []space) (gaps []recordrelations.Incomplete) {
	for _, s := range spaces {
		if !s.from.whole {
			gaps = append(gaps, unlisted(s.id, 1))
		}
	}
	return gaps
}

func (r reader) workspaces(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkspacesRow, []recordrelations.Incomplete, error) {
	asked := filterOn(req, "workspace_id")
	lanes, err := r.lanes(ctx)
	if err != nil {
		return nil, nil, err
	}
	_, spaces, err := r.spaces(ctx, lanes, asked)
	if err != nil {
		return nil, nil, err
	}
	out, gaps := make([]recordrelations.WorkspacesRow, 0, len(spaces)+1), untraced(spaces)
	// Coordinators work in the project, and so does a worker with no lane.
	if !r.isWorker || len(lanes) == 0 {
		row, err := r.projectWorkspace(ctx)
		if err != nil {
			return nil, nil, err
		}
		if asked.wants(row.WorkspaceId) {
			out = append(out, row)
			if row.State == Unknown {
				gaps = append(gaps, unlisted(row.WorkspaceId, 1))
			}
		}
	}
	for _, s := range spaces {
		state, restorable, err := r.laneState(ctx, s.Lane)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, recordrelations.WorkspacesRow{
			WorkspaceId: s.id, TaskId: stringPtr(s.JobID), Kind: s.kind(KindStacked, KindWorker), State: state,
			Restorable: flag(restorable), OriginId: stringPtr(s.originID()), CreatedAt: stringPtr(s.PreparedAt),
		})
	}
	return out, gaps, nil
}

func (r reader) projectWorkspace(ctx context.Context) (recordrelations.WorkspacesRow, error) {
	projectID, err := r.projectOf(ctx, r.session)
	if err != nil {
		return recordrelations.WorkspacesRow{}, err
	}
	state := Unknown
	if roots := r.src.Roots(ctx, &api.WorkerTask{ProjectID: projectID}); len(roots) > 0 {
		state = StateLive
		for _, root := range roots {
			switch folderState(ctx, root.Path) {
			case StateLive:
			case Unknown:
				state = Unknown
			default:
				return recordrelations.WorkspacesRow{WorkspaceId: "project:" + projectID, Kind: KindProject, State: string(workerworkspace.StateGone)}, nil
			}
		}
	}
	return recordrelations.WorkspacesRow{WorkspaceId: "project:" + projectID, Kind: KindProject, State: state}, nil
}

// folderState reports whether a project folder is there. Only a folder that is
// missing from one that can be read is gone: a whole missing path may lie on a
// volume that is not mounted.
func folderState(ctx context.Context, dir string) string {
	_, err := os.Stat(dir)
	if err == nil {
		return StateLive
	}
	if errors.Is(err, fs.ErrNotExist) {
		if _, parentErr := os.Stat(filepath.Dir(dir)); parentErr == nil {
			return string(workerworkspace.StateGone)
		}
	}
	slog.WarnContext(ctx, "read a project folder", "dir", dir, "error", err)
	return Unknown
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
	lanes, err := r.lanes(ctx)
	if err != nil {
		return nil, nil, err
	}
	_, spaces, err := r.spaces(ctx, lanes, filter{})
	if err != nil {
		return nil, nil, err
	}
	out, gaps := make([]recordrelations.WorkspaceOriginsRow, 0, len(spaces)), untraced(spaces)
	for _, s := range spaces {
		row := recordrelations.WorkspaceOriginsRow{
			OriginId: s.originID(), TaskId: stringPtr(s.JobID), Kind: s.kind(OriginResult, OriginSnapshot),
		}
		if s.from.nearest && len(s.from.results) > 0 {
			row.ResultRef = stringPtr(s.from.results[0].ResultID)
		}
		if roots, err := workspace.LoadBranchRoots(s.Root); err != nil {
			slog.WarnContext(ctx, "read the folders of a workspace", "workspace_id", s.id, "error", err)
			if s.from.whole {
				gaps = append(gaps, unlisted(s.id, 1))
			}
		} else {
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
	return out, gaps, nil
}

// includedResults lists the results a workspace was stacked on, and those the
// project already held when it was prepared. It follows recorded lineage only;
// matching bytes establish nothing.
func (r reader) includedResults(ctx context.Context, req recordrelations.Request) (out []recordrelations.IncludedResultsRow, gaps []recordrelations.Incomplete, err error) {
	lanes, err := r.lanes(ctx)
	if err != nil {
		return nil, nil, err
	}
	c, spaces, err := r.spaces(ctx, lanes, filterOn(req, "workspace_id"))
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
		for i, res := range s.from.results {
			switch {
			case i > 0:
				add(res, IncludedTransitive)
			case s.from.nearest:
				add(res, IncludedDirect)
			default:
				add(res, Unknown)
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
