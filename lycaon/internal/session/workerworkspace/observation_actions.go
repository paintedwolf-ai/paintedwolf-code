package workerworkspace

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/fspath"
	"os"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/tools"
)

// WorkspaceObservationOps provides read/write observation, verification binding,
// trunk change delivery, and next-turn notice draining on a worker workspace Service.
type WorkspaceObservationOps struct{ svc *Service }

// ObserveWorkerRead implements tools.WorkerObservationCoordinator for structured read facts.
func (o *WorkspaceObservationOps) ObserveWorkerRead(ctx context.Context, tctx tools.ToolContext, facts tools.WorkerFileObservationFacts) {
	if o == nil || o.svc == nil {
		return
	}
	jobID := firstNonEmpty(tctx.Identity.WorkerJobID, workercontext.Job(ctx))
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	if jobID == "" && sessionID == "" && strings.TrimSpace(tctx.Source.WorkerBranchRoot) == "" {
		return
	}
	_, _ = o.ObserveReadWithFacts(
		jobID,
		sessionID,
		tctx.ActiveRootPath(),
		tctx.Source.WorkerBranchRoot,
		tctx.Source.Roots,
		facts,
	)
}

// ObserveReadWithFacts records a file read observation using structured facts from the read boundary
// without performing a second file read. When digest facts are unavailable, it preserves explicit
// unknown/partial evidence.
func (o *WorkspaceObservationOps) ObserveReadWithFacts(
	jobID, childSessionID, workspacePath, branchRoot string,
	roots []projectroot.RootRef,
	facts tools.WorkerFileObservationFacts,
) (observation.SourceObservation, bool) {
	if o == nil || o.svc == nil || (facts.RelPath == "" && facts.AbsPath == "") {
		return observation.SourceObservation{}, false
	}
	tr := o.svc.EnsureTracker(jobID, childSessionID, workspacePath, branchRoot, roots)
	if tr == nil {
		return observation.SourceObservation{}, false
	}
	qpath, diskPath := resolveFactsPath(workspacePath, branchRoot, roots, facts)
	layer := resolveObservationLayer(o.svc, tr, jobID, qpath, facts.Layer)
	sha := strings.TrimSpace(facts.SHA256)
	if !facts.Complete {
		sha = ""
	}
	ev := layeredfs.ObservationEvent{
		Path:      qpath,
		Layer:     layer,
		Kind:      layeredfs.ObserveRead,
		SHA256:    sha,
		Size:      facts.Size,
		ModTimeNS: facts.ModTimeNS,
		Ino:       facts.Ino,
		Dev:       facts.Dev,
	}
	if ev.ModTimeNS == 0 && ev.Ino == 0 && diskPath != "" {
		populateStatOnly(&ev, diskPath)
	}
	return tr.RecordServerFSObservation(ev), true
}

// RecordUpperWriteWithFacts records a worker-initiated upper write using structured write facts,
// pinning the path as LayerPrivate without re-reading the file from disk.
func (o *WorkspaceObservationOps) RecordUpperWriteWithFacts(
	jobID, childSessionID, workspacePath, branchRoot string,
	roots []projectroot.RootRef,
	facts tools.WorkerFileObservationFacts,
) {
	if o == nil || o.svc == nil || (facts.RelPath == "" && facts.AbsPath == "") {
		return
	}
	tr := o.svc.EnsureTracker(jobID, childSessionID, workspacePath, branchRoot, roots)
	if tr == nil {
		return
	}
	qpath, diskPath := resolveFactsPath(workspacePath, branchRoot, roots, facts)
	sha := strings.TrimSpace(facts.SHA256)
	if !facts.Complete {
		sha = ""
	}
	modNS := facts.ModTimeNS
	if modNS == 0 {
		modNS = time.Now().UnixNano()
	}
	ev := layeredfs.ObservationEvent{
		Path:      qpath,
		Layer:     layeredfs.LayerPrivate,
		Kind:      layeredfs.ObserveRead,
		SHA256:    sha,
		Size:      facts.Size,
		ModTimeNS: modNS,
		Ino:       facts.Ino,
		Dev:       facts.Dev,
	}
	if ev.Ino == 0 && diskPath != "" {
		populateStatOnly(&ev, diskPath)
	}
	tr.RecordServerFSObservation(ev)
	tr.RecordWorkerMutation(qpath, observation.TrunkWriteInPlace)
}

// SnapshotVerificationStart implements tools.WorkerVerificationStartSnapshotter.
func (o *WorkspaceObservationOps) SnapshotVerificationStart(ctx context.Context, tctx tools.ToolContext) tools.VerificationStartSnapshot {
	if o == nil || o.svc == nil {
		return tools.VerificationStartSnapshot{}
	}
	jobID := firstNonEmpty(tctx.Identity.WorkerJobID, workercontext.Job(ctx))
	sessionID := strings.TrimSpace(tctx.Identity.SessionID)
	tr := o.svc.TrackerFor(jobID, sessionID, tctx.Source.WorkerBranchRoot, tctx.ActiveRootPath())
	if tr == nil {
		return tools.VerificationStartSnapshot{}
	}
	snap := tr.SnapshotScopeGeneration(nil)
	var watchEpochs map[string]tools.WatchEpochSnapshot
	if len(snap.RootWatchEpochs) > 0 {
		watchEpochs = make(map[string]tools.WatchEpochSnapshot, len(snap.RootWatchEpochs))
		for rID, ep := range snap.RootWatchEpochs {
			watchEpochs[rID] = tools.WatchEpochSnapshot{BootID: ep.BootID, Value: ep.Value}
		}
	}
	return tools.VerificationStartSnapshot{
		ScopeSourceGeneration: snap.ScopeSourceGeneration,
		RootSourceGenerations: snap.RootSourceGenerations,
		RootWatchEpochs:       watchEpochs,
	}
}

// BindVerificationReceipt snapshots and binds the current observed sources and scope generation
// on the worker workspace's scoped tracker.
func (o *WorkspaceObservationOps) BindVerificationReceipt(
	jobID, childSessionID, workspacePath, branchRoot, checkID, checkpointID string,
	scopeRoots []string,
) (observation.VerificationBinding, bool) {
	return o.BindVerificationReceiptAt(jobID, childSessionID, workspacePath, branchRoot, checkID, checkpointID, scopeRoots, observation.ScopeGenerationSnapshot{})
}

// BindVerificationReceiptAt snapshots and binds observed sources with the scope generation
// captured at check start when start is populated.
func (o *WorkspaceObservationOps) BindVerificationReceiptAt(
	jobID, childSessionID, workspacePath, branchRoot, checkID, checkpointID string,
	scopeRoots []string,
	start observation.ScopeGenerationSnapshot,
) (observation.VerificationBinding, bool) {
	if o == nil || o.svc == nil {
		return observation.VerificationBinding{}, false
	}
	tr := o.svc.EnsureTracker(jobID, childSessionID, workspacePath, branchRoot, nil)
	if tr == nil {
		return observation.VerificationBinding{}, false
	}
	checkID = strings.TrimSpace(checkID)
	checkpointID = strings.TrimSpace(checkpointID)
	binding := tr.BindVerificationReceiptAt(checkID, checkpointID, scopeRoots, start)

	o.svc.obsMu.Lock()
	defer o.svc.obsMu.Unlock()
	if st := lookupStateLocked(&o.svc.WorkspaceTrackerRegistry, jobID, childSessionID, branchRoot, workspacePath); st != nil {
		if checkpointID != "" {
			st.CheckpointID = checkpointID
		}
		if checkID != "" {
			st.Bindings[checkID] = binding
		}
	}
	return binding, true
}

// RecordLowerTrunkChange dispatches a lower trunk mutation to all active workspace trackers
// (or the tracker matching key when key is non-empty).
func (o *WorkspaceObservationOps) RecordLowerTrunkChange(key string, ev observation.TrunkChangeEvent) []observation.InvalidationEvent {
	if o == nil || o.svc == nil {
		return nil
	}
	targets := collectTargetTrackers(&o.svc.WorkspaceTrackerRegistry, key)
	var out []observation.InvalidationEvent
	for _, tr := range targets {
		out = append(out, tr.RecordTrunkChange(ev)...)
	}
	return out
}

// RecordWatcherOverflow marks trunk observations as uncertain on matching workspace trackers.
func (o *WorkspaceObservationOps) RecordWatcherOverflow(key, rootID, reason string) {
	if o == nil || o.svc == nil {
		return
	}
	for _, tr := range collectTargetTrackers(&o.svc.WorkspaceTrackerRegistry, key) {
		tr.RecordWatcherOverflow(rootID, reason)
	}
}

// RecordWatchOpening records a pure watcher opening resync at openingEpoch on matching workspace trackers.
func (o *WorkspaceObservationOps) RecordWatchOpening(key, rootID string, openingEpoch observation.WatchEpoch, reason string) {
	if o == nil || o.svc == nil {
		return
	}
	for _, tr := range collectTargetTrackers(&o.svc.WorkspaceTrackerRegistry, key) {
		tr.RecordWatchOpening(rootID, openingEpoch, reason)
	}
}

// DrainTrunkChangedNotice consumes and formats any pending trunk.changed notice for the next model turn.
func (o *WorkspaceObservationOps) DrainTrunkChangedNotice(keys ...string) (*observation.TrunkChangedNotice, string) {
	if o == nil || o.svc == nil {
		return nil, ""
	}
	tr := o.svc.TrackerFor(keys...)
	if tr == nil {
		return nil, ""
	}
	notice, ok := tr.ConsumeTrunkChangedNotice()
	if !ok || notice == nil {
		return nil, ""
	}
	raw, err := json.Marshal(notice)
	if err != nil {
		return notice, observation.TrunkChangedEventType
	}
	return notice, observation.TrunkChangedEventType + ": " + string(raw)
}

func populateStatOnly(ev *layeredfs.ObservationEvent, diskPath string) {
	info, err := os.Lstat(diskPath)
	if err != nil {
		return
	}
	if ev.Size == 0 {
		ev.Size = info.Size()
	}
	if ev.ModTimeNS == 0 {
		ev.ModTimeNS = info.ModTime().UnixNano()
	}
	if observed := fspath.ObserveFile(info); observed.Known {
		if ev.Ino == 0 {
			ev.Ino = observed.Identity.Inode
		}
		if ev.Dev == 0 {
			ev.Dev = observed.Identity.Device
		}
	}
}
