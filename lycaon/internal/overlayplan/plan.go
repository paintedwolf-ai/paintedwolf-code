package overlayplan

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultFiles is the normalized list of workspace paths a worker result
// changes when landed. Production callers obtain it only from
// worker.MergeService.ResultFiles so merge planning and landing agree on
// every round, including stacked and stopped rounds.
type ResultFiles struct {
	Paths []string
}

// PrerequisiteState classifies what became of a prerequisite job ID recorded
// in a stored overlay preview before display handles are assembled.
type PrerequisiteState int

const (
	// PrerequisiteUnknown means the prerequisite job is unknown or reached a
	// non-landed state not carried by any open result; the preview is stale.
	PrerequisiteUnknown PrerequisiteState = iota
	// PrerequisiteLanded means the prerequisite's changes already landed; the
	// preview was built before that landing and is stale until re-previewed
	// against the updated trunk.
	PrerequisiteLanded
	// PrerequisiteOpen means the prerequisite is still open (either directly
	// or carried by a newer open result of the same worker); Handle names the
	// open result that now carries it.
	PrerequisiteOpen
)

// PrerequisiteResolution is the disposition-backed outcome of resolving one
// preview prerequisite job ID.
type PrerequisiteResolution struct {
	State  PrerequisiteState
	Handle string
}

// PreviewSnapshot is overlay-level fields from the latest preview_overlay / promote_overlay.
type PreviewSnapshot struct {
	PromoteOrder  api.WorkerPromoteOrderKind
	PromoteAfter  []string
	BlockedBy     []string
	CleanPaths    []string
	ConflictPaths []string
}

// LatestResult names a job whose result is its worker's latest open change,
// and records whether workerstate.DeriveResult currently admits promoting it.
type LatestResult struct {
	WorkerID   string
	Worker     string
	Handle     string
	Ordinal    int64
	CanPromote bool
}

// Inputs supplies the external state Build needs for one session.
type Inputs struct {
	Preview      func(sessionID, jobID string) (PreviewSnapshot, bool)
	Latest       map[string]LatestResult
	ResultFiles  func(task api.WorkerTask) (ResultFiles, error)
	Prerequisite func(jobID string) (PrerequisiteResolution, error)
}

// Build assembles a session-level promote sequence and overlap graph over each
// worker's latest pending result, named by handle. Landing that result
// disposes the worker's earlier rounds, so they take no place of their own.
func Build(
	sessionID string,
	tasks []api.WorkerTask,
	in Inputs,
) (api.OverlayMergePlan, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return api.OverlayMergePlan{}, nil
	}
	var pending []api.WorkerTask
	for _, task := range tasks {
		if strings.TrimSpace(task.ParentSessionID) != sessionID {
			continue
		}
		// A future merge phase holds review open, but cannot authorize
		// previewing an overlay or recommending it for promotion.
		if !task.Status.IsTerminal() || !task.MergeStatus.IsInFlight() {
			continue
		}
		if in.Latest[task.ID].Handle == "" {
			continue
		}
		pending = append(pending, task)
	}
	if len(pending) == 0 {
		return api.OverlayMergePlan{}, nil
	}
	if in.ResultFiles == nil {
		return api.OverlayMergePlan{}, errors.New("overlay merge plan: result files resolver is required")
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })

	promotableSet := map[string]struct{}{}
	pathToHandles := map[string][]string{}
	entries := make([]api.OverlayMergePlanEntry, 0, len(pending))
	promotableEntries := make([]api.OverlayMergePlanEntry, 0, len(pending))
	overlapsUnknown := false

	for _, task := range pending {
		named := in.Latest[task.ID]
		rf, err := in.ResultFiles(task)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return api.OverlayMergePlan{}, err
			}
			entries = append(entries, api.OverlayMergePlanEntry{
				OverlayID:   named.Handle,
				Worker:      named.Worker,
				AgentType:   strings.TrimSpace(task.AgentType),
				FilesUnread: true,
			})
			overlapsUnknown = true
			continue
		}
		paths := NormalizePaths(rf.Paths)
		for _, p := range paths {
			pathToHandles[p] = append(pathToHandles[p], named.Handle)
		}
		entry := api.OverlayMergePlanEntry{
			OverlayID:    named.Handle,
			Worker:       named.Worker,
			AgentType:    strings.TrimSpace(task.AgentType),
			ChangedPaths: paths,
		}
		prereqStale, err := applyPreviewSnapshot(&entry, sessionID, task.ID, in)
		if err != nil {
			return api.OverlayMergePlan{}, err
		}
		entries = append(entries, entry)
		if !prereqStale && named.CanPromote && promotableOverlayLeg(task) {
			promotableSet[named.Handle] = struct{}{}
			promotableEntries = append(promotableEntries, entry)
		}
	}

	for path := range pathToHandles {
		pathToHandles[path] = idset.UnionSorted(nil, pathToHandles[path])
	}

	var shared []api.OverlayMergeSharedPath
	for path, ids := range pathToHandles {
		if len(ids) < 2 {
			continue
		}
		shared = append(shared, api.OverlayMergeSharedPath{
			Path:       path,
			OverlayIDs: ids,
		})
	}
	sort.Slice(shared, func(i, j int) bool { return shared[i].Path < shared[j].Path })

	sequence := promoteSequence(promotableEntries, promotableSet, shared)

	return api.OverlayMergePlan{
		PendingCount:    len(pending),
		PromoteSequence: sequence,
		SharedPaths:     shared,
		OverlapsUnknown: overlapsUnknown,
		Entries:         entries,
	}, nil
}

func applyPreviewSnapshot(
	entry *api.OverlayMergePlanEntry,
	sessionID string,
	jobID string,
	in Inputs,
) (bool, error) {
	if in.Preview == nil {
		entry.PreviewStale = true
		return false, nil
	}
	snap, ok := in.Preview(sessionID, jobID)
	if !ok {
		entry.PreviewStale = true
		return false, nil
	}
	after, afterStale, err := resolvePrerequisiteIDs(snap.PromoteAfter, entry.OverlayID, in)
	if err != nil {
		return false, err
	}
	blocked, blockedStale, err := resolvePrerequisiteIDs(snap.BlockedBy, entry.OverlayID, in)
	if err != nil {
		return false, err
	}
	entry.PromoteOrder = snap.PromoteOrder
	entry.PromoteAfter = after
	entry.BlockedBy = blocked
	entry.ConflictPaths = append([]string(nil), snap.ConflictPaths...)
	entry.CleanPaths = append([]string(nil), snap.CleanPaths...)
	if afterStale || blockedStale {
		entry.PreviewStale = true
		return true, nil
	}
	return false, nil
}

func resolvePrerequisiteIDs(jobIDs []string, selfHandle string, in Inputs) ([]string, bool, error) {
	var out []string
	stale := false
	for _, raw := range jobIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if in.Prerequisite != nil {
			res, err := in.Prerequisite(id)
			if err != nil {
				return nil, false, err
			}
			switch res.State {
			case PrerequisiteLanded:
				// Any sibling that has already landed changed workspace paths this
				// preview depended on (whether blocked_by, sequential, or clean_after),
				// so the preview is out of date until re-previewed against the new trunk.
				stale = true
			case PrerequisiteOpen:
				if h := strings.TrimSpace(res.Handle); h != "" {
					if h != selfHandle {
						out = append(out, h)
					}
				} else {
					stale = true
				}
			default:
				stale = true
			}
			continue
		}
		if h := in.Latest[id].Handle; h != "" {
			if h != selfHandle {
				out = append(out, h)
			}
		} else {
			stale = true
		}
	}
	return idset.UnionSorted(nil, out), stale, nil
}

// Legacy results without an envelope or report retain their prior behavior.
// When present, each signal must positively allow recommending promotion.
func promotableOverlayLeg(task api.WorkerTask) bool {
	if task.Status != api.WorkerStatusComplete {
		return false
	}
	if task.Result == nil {
		return true
	}
	if report := task.Result.CompletionReport; report != nil && report.LegStatus != api.CompletionLegStatusComplete {
		return false
	}
	if task.Result.Status == "" {
		return true
	}
	status, declared := task.Result.DeclaredStatus()
	return declared && status.IsSucceeded()
}

// NormalizePaths cleans, deduplicates, and sorts workspace-relative paths
// while rejecting empty, dot, or parent-traversing entries.
func NormalizePaths(paths []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, raw := range paths {
		p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
		if p == "" || p == "." || sandbox.HasParentTraversal(p) {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// pruneBlockedPromoteCandidates removes any entry whose PromoteAfter names an
// overlay outside pending, iterating to a fixed point so transitive dependents
// are excluded as well.
func pruneBlockedPromoteCandidates(
	entries []api.OverlayMergePlanEntry,
	pending map[string]struct{},
) ([]api.OverlayMergePlanEntry, map[string]struct{}) {
	allowed := make(map[string]struct{}, len(pending))
	for id := range pending {
		allowed[id] = struct{}{}
	}
	for changed := true; changed; {
		changed = false
		for _, entry := range entries {
			if _, ok := allowed[entry.OverlayID]; !ok {
				continue
			}
			for _, after := range entry.PromoteAfter {
				after = strings.TrimSpace(after)
				if after == "" || after == entry.OverlayID {
					continue
				}
				if _, ok := allowed[after]; !ok {
					delete(allowed, entry.OverlayID)
					changed = true
					break
				}
			}
		}
	}
	if len(allowed) == 0 {
		return nil, nil
	}
	filtered := make([]api.OverlayMergePlanEntry, 0, len(allowed))
	for _, entry := range entries {
		if _, ok := allowed[entry.OverlayID]; ok {
			filtered = append(filtered, entry)
		}
	}
	return filtered, allowed
}

func promoteSequence(
	entries []api.OverlayMergePlanEntry,
	pending map[string]struct{},
	shared []api.OverlayMergeSharedPath,
) []string {
	if len(entries) == 0 {
		return nil
	}
	entries, pending = pruneBlockedPromoteCandidates(entries, pending)
	if len(pending) == 0 {
		return nil
	}
	inDegree := map[string]int{}
	blockedBy := map[string][]string{}
	for id := range pending {
		inDegree[id] = 0
	}
	for _, entry := range entries {
		for _, sibling := range entry.BlockedBy {
			sibling = strings.TrimSpace(sibling)
			if sibling == "" {
				continue
			}
			if _, ok := pending[sibling]; !ok {
				continue
			}
			// blocked_by: promote this overlay before listed siblings land.
			blockedBy[sibling] = append(blockedBy[sibling], entry.OverlayID)
		}
		for _, after := range entry.PromoteAfter {
			after = strings.TrimSpace(after)
			if after == "" {
				continue
			}
			if _, ok := pending[after]; !ok {
				continue
			}
			// promote_after: this overlay becomes clean only after listed siblings promote.
			blockedBy[entry.OverlayID] = append(blockedBy[entry.OverlayID], after)
		}
	}
	for jobID, blockers := range blockedBy {
		seen := map[string]struct{}{}
		for _, b := range blockers {
			if _, ok := pending[b]; !ok {
				continue
			}
			if b == jobID {
				continue
			}
			if _, ok := seen[b]; ok {
				continue
			}
			seen[b] = struct{}{}
			inDegree[jobID]++
		}
		blockedBy[jobID] = idset.UnionSorted(nil, blockers)
	}

	if len(shared) > 0 {
		sharedCount := map[string]int{}
		for _, row := range shared {
			for _, id := range row.OverlayIDs {
				sharedCount[id]++
			}
		}
		for i := 0; i < len(entries); i++ {
			for j := i + 1; j < len(entries); j++ {
				a, b := entries[i], entries[j]
				if !entriesSharePath(a, b) {
					continue
				}
				if a.PreviewStale && b.PreviewStale {
					first, second := a.OverlayID, b.OverlayID
					if sharedCount[a.OverlayID] > sharedCount[b.OverlayID] {
						first, second = b.OverlayID, a.OverlayID
					} else if sharedCount[a.OverlayID] == sharedCount[b.OverlayID] && a.OverlayID > b.OverlayID {
						first, second = b.OverlayID, a.OverlayID
					}
					if !hasBlocker(blockedBy, second, first) {
						blockedBy[second] = append(blockedBy[second], first)
						inDegree[second]++
					}
				}
			}
		}
	}

	var queue []string
	for id, deg := range inDegree {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)

	var sequence []string
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		sequence = append(sequence, id)
		for blockedID, blockers := range blockedBy {
			for _, b := range blockers {
				if b != id {
					continue
				}
				inDegree[blockedID]--
				if inDegree[blockedID] == 0 {
					queue = append(queue, blockedID)
				}
				break
			}
		}
		sort.Strings(queue)
	}
	if len(sequence) < len(entries) {
		seen := map[string]struct{}{}
		for _, id := range sequence {
			seen[id] = struct{}{}
		}
		var rest []string
		for id := range pending {
			if _, ok := seen[id]; ok {
				continue
			}
			rest = append(rest, id)
		}
		sort.Slice(rest, func(i, j int) bool {
			if inDegree[rest[i]] != inDegree[rest[j]] {
				return inDegree[rest[i]] < inDegree[rest[j]]
			}
			return rest[i] < rest[j]
		})
		sequence = append(sequence, rest...)
	}
	return sequence
}

func entriesSharePath(a, b api.OverlayMergePlanEntry) bool {
	if len(a.ChangedPaths) == 0 || len(b.ChangedPaths) == 0 {
		return false
	}
	set := map[string]struct{}{}
	for _, p := range a.ChangedPaths {
		set[p] = struct{}{}
	}
	for _, p := range b.ChangedPaths {
		if _, ok := set[p]; ok {
			return true
		}
	}
	return false
}

func hasBlocker(blockedBy map[string][]string, jobID, blocker string) bool {
	for _, b := range blockedBy[jobID] {
		if b == blocker {
			return true
		}
	}
	return false
}
