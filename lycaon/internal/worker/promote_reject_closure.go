package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type rejectClosure struct {
	later    []string
	orphaned []string
	updates  []MergeStatusUpdate
}

// collectRejectionClosure walks the actual dependency edges starting from
// overlayID: the worker's own non-refreshed later rounds and any stacked tasks
// (including not-yet-delivered ones) whose scope.base_overlay_id names any
// rejected or orphaned job, transitively.
func (s *MergeService) collectRejectionClosure(ctx context.Context, sessionID, overlayID string, rootTask *api.WorkerTask, directLater []string) (rejectClosure, error) {
	var allLive []api.WorkerTask
	if s.Sessions != nil {
		var err error
		allLive, err = s.Sessions.ListLiveOverlaysForSession(ctx, sessionID)
		if err != nil {
			return rejectClosure{}, err
		}
	}
	byID := make(map[string]api.WorkerTask, len(allLive)+1)
	if rootTask != nil {
		byID[overlayID] = *rootTask
	}
	childrenByBase := make(map[string][]api.WorkerTask)
	liveByChildSession := make(map[string][]api.WorkerTask)
	for _, t := range allLive {
		byID[t.ID] = t
		if t.Scope != nil {
			if baseID := strings.TrimSpace(t.Scope.BaseOverlayID); baseID != "" {
				childrenByBase[baseID] = append(childrenByBase[baseID], t)
			}
		}
		if cs := strings.TrimSpace(t.ChildSessionID); cs != "" {
			liveByChildSession[cs] = append(liveByChildSession[cs], t)
		}
	}

	out := rejectClosure{
		updates: []MergeStatusUpdate{{JobID: overlayID, Status: api.WorkerMergeStatusRejected}},
	}
	seen := map[string]bool{overlayID: true}
	queue := []string{overlayID}

	lookupTask := func(id string) *api.WorkerTask {
		if t, ok := byID[id]; ok {
			copyTask := t
			return &copyTask
		}
		if s.Queue != nil {
			if t, ok := s.Queue.Get(id); ok && t != nil {
				byID[id] = *t
				return t
			}
		}
		return nil
	}

	enqueueLater := func(parentTask *api.WorkerTask, laterIDs []string, asRejected bool) error {
		for _, id := range laterIDs {
			if seen[id] {
				continue
			}
			laterTask := lookupTask(id)
			dep, err := s.sameLaneDependent(parentTask, laterTask)
			if err != nil {
				return err
			}
			if !dep {
				continue
			}
			seen[id] = true
			if asRejected {
				out.updates = append(out.updates, MergeStatusUpdate{JobID: id, Status: api.WorkerMergeStatusRejected})
				out.later = append(out.later, id)
			} else {
				out.updates = append(out.updates, MergeStatusUpdate{JobID: id, Status: api.WorkerMergeStatusOrphaned})
				out.orphaned = append(out.orphaned, id)
			}
			queue = append(queue, id)
		}
		return nil
	}

	for len(queue) > 0 {
		curID := queue[0]
		queue = queue[1:]
		curTask := lookupTask(curID)

		// 1. Follow the worker's own later rounds that carried curID's changes.
		if curID == overlayID {
			if err := enqueueLater(curTask, directLater, true); err != nil {
				return rejectClosure{}, err
			}
		} else {
			if s.Store != nil {
				pending, _, err := s.Store.LaterRounds(ctx, curID)
				if err != nil {
					return rejectClosure{}, err
				}
				if err := enqueueLater(curTask, pending, false); err != nil {
					return rejectClosure{}, err
				}
			}
			// Also catch not-yet-delivered later rounds of an orphaned worker.
			if curTask != nil && strings.TrimSpace(curTask.ChildSessionID) != "" {
				var inflightLater []string
				for _, peer := range liveByChildSession[strings.TrimSpace(curTask.ChildSessionID)] {
					if peer.ID == curID || seen[peer.ID] {
						continue
					}
					if !peer.CreatedAt.IsZero() && !curTask.CreatedAt.IsZero() && peer.CreatedAt.Before(curTask.CreatedAt) {
						continue
					}
					inflightLater = append(inflightLater, peer.ID)
				}
				if err := enqueueLater(curTask, inflightLater, false); err != nil {
					return rejectClosure{}, err
				}
			}
		}

		// 2. Follow stacked dependents whose scope.base_overlay_id names curID.
		for _, child := range childrenByBase[curID] {
			if seen[child.ID] {
				continue
			}
			seen[child.ID] = true
			out.updates = append(out.updates, MergeStatusUpdate{JobID: child.ID, Status: api.WorkerMergeStatusOrphaned})
			out.orphaned = append(out.orphaned, child.ID)
			queue = append(queue, child.ID)
		}
	}

	return out, nil
}

// sameLaneDependent reports whether laterTask carries earlierTask's changes on
// the same lane (or through checkpoint ancestry). A result rebuilt from the
// project after a lane refresh has a different workspace root and no checkpoint
// ancestry edge back to earlierTask, so it is not dependent.
func (s *MergeService) sameLaneDependent(earlierTask, laterTask *api.WorkerTask) (bool, error) {
	if earlierTask == nil || laterTask == nil {
		return true, nil
	}
	earlyRoot := strings.TrimSpace(earlierTask.WorkspaceRoot)
	laterRoot := strings.TrimSpace(laterTask.WorkspaceRoot)
	if earlyRoot == "" || laterRoot == "" || earlyRoot == laterRoot {
		return true, nil
	}
	// Different workspace roots mean a lane switch (refresh or reset) or
	// workspace rebuild happened. Follow explicit base_overlay_id first, then
	// check whether laterTask's sealed checkpoint or recorded workspace base
	// reaches earlierTask's checkpoint.
	if laterTask.Scope != nil && strings.TrimSpace(laterTask.Scope.BaseOverlayID) == strings.TrimSpace(earlierTask.ID) {
		return true, nil
	}
	store, earlyManifest, hasEarly, err := session.OpenTaskCheckpointStore(earlierTask, "")
	if err != nil {
		return false, err
	}
	if !hasEarly || earlyManifest.CheckpointID == "" {
		return false, nil
	}
	var walk []string
	_, laterManifest, hasLater, err := session.OpenTaskCheckpointStore(laterTask, "")
	if err != nil {
		return false, err
	}
	if hasLater && laterManifest.CheckpointID != "" {
		walk = append(walk, laterManifest.CheckpointID)
	}
	meta, mErr := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(laterRoot)))
	if mErr != nil && !errors.Is(mErr, os.ErrNotExist) {
		return false, mErr
	}
	if mErr == nil {
		if id := strings.TrimSpace(meta.LastPublishedCheckpointID); id != "" {
			walk = append(walk, id)
		}
		for _, id := range meta.ParentCheckpointIDs {
			if id = strings.TrimSpace(id); id != "" {
				walk = append(walk, id)
			}
		}
	}
	if len(walk) == 0 {
		return false, nil
	}
	seen := map[string]bool{}
	for len(walk) > 0 {
		id := walk[0]
		walk = walk[1:]
		if id == "" || seen[id] {
			continue
		}
		if id == earlyManifest.CheckpointID {
			return true, nil
		}
		seen[id] = true
		m, lErr := store.LoadManifest(id)
		if lErr != nil {
			return false, lErr
		}
		walk = append(walk, m.ParentCheckpoints...)
	}
	return false, nil
}
