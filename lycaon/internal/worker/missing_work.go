package worker

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// maxMissingPaths bounds the paths one worker's facts name.
const maxMissingPaths = 12

// InterruptedWorkReader lists the unsaved changes set aside from a round's lost views.
type InterruptedWorkReader interface {
	InterruptedWork(root string, round recovery.RoundID) ([]recovery.InterruptedWorkingRecord, bool, error)
}

var _ InterruptedWorkReader = (*workspace.Manager)(nil)

type missingWorkPath struct {
	rootID string
	prefix string
	rel    string
}

// MissingWork names the unsaved changes that an interruption left out of a round's workspace, or nil
// when nothing was. That can be an interruption of the round itself, or the one that lost the
// workspace the round's own replaced. Facts that cannot be read are stated as unread, so one damaged
// record does not hold up the requests that carry them.
func (b *BranchService) MissingWork(ctx context.Context, jobID string) (*api.WorkerMissingWork, error) {
	b.mu.Lock()
	reader, readable := b.workerWorkspace.(InterruptedWorkReader)
	lanes := b.lanes
	b.mu.Unlock()
	if !readable {
		return nil, nil
	}
	out := &api.WorkerMissingWork{}
	var paths []missingWorkPath
	for root := ""; jobID != ""; {
		if root == "" {
			task, _, err := b.store.readTask(ctx, jobID)
			var damaged *jobstate.DamagedError
			if errors.As(err, &damaged) {
				out.Unread = true
				break
			}
			if err != nil {
				return nil, err
			}
			if task == nil {
				break
			}
			root = strings.TrimSpace(task.WorkspaceRoot)
			if root == "" && lanes != nil {
				laneRoot, laneErr := lanes.LaneRoot(ctx, task)
				if laneErr != nil {
					return nil, laneErr
				}
				root = laneRoot
			}
		}
		if root != "" {
			records, unread, err := reader.InterruptedWork(root, recovery.RoundID(jobID))
			if err != nil {
				workerWorkspaceLog.Warn("read interrupted work", "job_id", jobID, "err", err)
				out.Unread = true
			} else {
				out.Unread = out.Unread || unread
				paths = addMissingWork(out, paths, root, records)
			}
		}
		if lanes == nil || lanes.Records == nil {
			break
		}
		lost, ok, err := lanes.Records.RoundOfLostLane(ctx, jobID)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if out.StartedFrom == "" {
			if lost.StartedFrom == workerrecords.StartedFromProject {
				out.StartedFrom = workerrecords.StartedFromProject
			} else if lost.StartedFrom != "" {
				out.StartedFrom = "saved"
			}
		}
		jobID, root = lost.LostRoundJobID, lost.LostLaneRef
		if jobID == "" && root != "" {
			records, unread, err := reader.InterruptedWork(root, "")
			if err != nil {
				workerWorkspaceLog.Warn("read interrupted work", "root", root, "err", err)
				out.Unread = true
			} else {
				out.Unread = out.Unread || unread
				paths = addMissingWork(out, paths, root, records)
			}
			break
		}
	}
	slices.SortFunc(paths, func(a, b missingWorkPath) int {
		return cmp.Or(cmp.Compare(a.prefix, b.prefix), cmp.Compare(a.rootID, b.rootID), cmp.Compare(a.rel, b.rel))
	})
	paths = slices.CompactFunc(paths, func(a, b missingWorkPath) bool {
		return a.rootID == b.rootID && a.rel == b.rel
	})
	for _, p := range paths {
		out.Paths = append(out.Paths, p.prefix+p.rel)
	}
	if len(out.Paths) == 0 && !out.PathsUnknown && !out.Unread {
		return nil, nil
	}
	if len(out.Paths) > maxMissingPaths {
		out.PathsOmitted = len(out.Paths) - maxMissingPaths
		out.Paths = out.Paths[:maxMissingPaths]
	}
	return out, nil
}

// addMissingWork adds what the round's own interruptions set aside, naming paths
// strictly from the layout recorded for branchRoot.
func addMissingWork(
	out *api.WorkerMissingWork,
	paths []missingWorkPath,
	branchRoot string,
	records []recovery.InterruptedWorkingRecord,
) []missingWorkPath {
	if len(records) == 0 {
		return paths
	}
	knownRoots := map[string]projectroot.RootRef{}
	if roots, err := workspace.LoadBranchRoots(branchRoot); err == nil {
		for _, r := range roots {
			if id := strings.TrimSpace(r.ID); id != "" {
				knownRoots[id] = r
			}
		}
	}
	for _, record := range records {
		out.PathsUnknown = out.PathsUnknown || record.UnknownScope
		if record.QuarantineDir != "" {
			out.Folders = append(out.Folders, record.QuarantineDir)
		}
		for _, affected := range record.AffectedPaths {
			ref, ok := knownRoots[affected.RootID]
			if !ok {
				out.PathsUnknown = true
				continue
			}
			prefix := ""
			if !ref.IsPrimary {
				label := strings.TrimSpace(ref.Label)
				if label == "" {
					out.PathsUnknown = true
					continue
				}
				prefix = "@" + label + "/"
			}
			paths = append(paths, missingWorkPath{
				rootID: affected.RootID,
				prefix: prefix,
				rel:    affected.Rel,
			})
		}
	}
	return paths
}
