package sessions

import (
	"container/heap"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/tools"
)

const (
	scopeWholeWalk       = "whole_walk"
	scopeDelta           = "delta"
	scopeEpochOnly       = "epoch_only"
	scopePublicationWait = "publication_wait"
)

const (
	coverageComplete   = "complete"
	coverageIncomplete = "incomplete"
)

// credentialProducerReason names what produced the work a step reconciles.
// Repository producer causes pass through unchanged.
type credentialProducerReason string

const (
	reasonNone            credentialProducerReason = ""
	reasonColdAdmit       credentialProducerReason = "cold_admit"
	reasonFullRequested   credentialProducerReason = "full_requested"
	reasonCoverageExpired credentialProducerReason = "coverage_expired"
	reasonEpochMismatch   credentialProducerReason = "epoch_mismatch"
	reasonEpochGap        credentialProducerReason = "epoch_gap"
	reasonWatcherEvent    credentialProducerReason = "watcher_event"
	reasonMutationEvent   credentialProducerReason = "mutation_event"
	reasonGitHostEvent    credentialProducerReason = "git_host_event"
	reasonTTLEvent        credentialProducerReason = "ttl_event"
	reasonIndexOnly       credentialProducerReason = "index_only"
	reasonHeadMoved       credentialProducerReason = "head_moved"
	reasonPublicationWait credentialProducerReason = "publication_wait"
	reasonResync          credentialProducerReason = "resync"
	reasonPendingOverflow credentialProducerReason = "pending_overflow"
	reasonUnknown         credentialProducerReason = "unknown"
)

// credentialStepCause names why a step's scope was chosen.
type credentialStepCause string

const (
	causeNone              credentialStepCause = ""
	causeCold              credentialStepCause = "cold"
	causeExpired           credentialStepCause = "expired"
	causeFullRequested     credentialStepCause = "full_requested"
	causeDeliberateRetry   credentialStepCause = "deliberate_retry"
	causeTransientRepair   credentialStepCause = "transient_repair"
	causeProbeRecovered    credentialStepCause = "probe_recovered"
	causeRootIdentityLost  credentialStepCause = "root_identity_lost"
	causeGap               credentialStepCause = "gap"
	causeOverflow          credentialStepCause = "overflow"
	causeCredentialDelta   credentialStepCause = "credential_delta"
	causeWorktreeDelta     credentialStepCause = "worktree_delta"
	causeIndexOnly         credentialStepCause = "index_only"
	causeHeadCovered       credentialStepCause = "head_covered"
	causeResync            credentialStepCause = "resync"
	causeOpeningSuppressed credentialStepCause = "opening_suppressed"
	causeIrrelevantContent credentialStepCause = "irrelevant_content"
	causePublicationWait   credentialStepCause = "publication_wait"
)

type queuedCredentialEvent struct {
	event    repochange.Event
	queuedAt time.Time
	ageSeq   uint64
}

type queuedAgeEntry struct {
	at  time.Time
	seq uint64
}

type queuedAgeHeap []queuedAgeEntry

func (h queuedAgeHeap) Len() int { return len(h) }
func (h queuedAgeHeap) Less(a, b int) bool {
	if h[a].at.Equal(h[b].at) {
		return h[a].seq < h[b].seq
	}
	return h[a].at.Before(h[b].at)
}
func (h queuedAgeHeap) Swap(a, b int) { h[a], h[b] = h[b], h[a] }
func (h *queuedAgeHeap) Push(x any)   { *h = append(*h, x.(queuedAgeEntry)) }
func (h *queuedAgeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// credentialQueueAge tracks the oldest live queued event in O(log n) push and O(1) amortized peek.
type credentialQueueAge struct {
	nextSeq uint64
	entries queuedAgeHeap
	live    map[uint64]struct{}
}

func (a *credentialQueueAge) push(at time.Time) uint64 {
	a.nextSeq++
	seq := a.nextSeq
	if a.live == nil {
		a.live = make(map[uint64]struct{})
	}
	a.live[seq] = struct{}{}
	heap.Push(&a.entries, queuedAgeEntry{at: at, seq: seq})
	return seq
}

func (a *credentialQueueAge) remove(seq uint64) {
	if seq == 0 || a.live == nil {
		return
	}
	delete(a.live, seq)
	if len(a.live) == 0 {
		a.entries = a.entries[:0]
	}
}

func (a *credentialQueueAge) oldestAgeMS(now time.Time) int64 {
	for len(a.entries) > 0 {
		top := a.entries[0]
		if _, ok := a.live[top.seq]; ok {
			if top.at.IsZero() {
				return 0
			}
			return max(int64(0), now.Sub(top.at).Milliseconds())
		}
		heap.Pop(&a.entries)
	}
	return 0
}

type credentialJobOwner struct {
	jobSeq uint64
	callID string
	role   string
	spanID string
}

// credentialProgressRecorder receives a joined job's cumulative work; a
// foreground preparation monitor counts it as progress.
type credentialProgressRecorder interface {
	RecordCumulativeWork(jobID string, totalCompleted int64) bool
}

type credentialProgressWaiter struct {
	jobID string
	mon   credentialProgressRecorder
}

func (r *credentialRoot) joinedJobID(jobSeq uint64) string {
	if r == nil || jobSeq == 0 {
		return ""
	}
	return fmt.Sprintf("credential:%s:%s:%d:%d", r.projectID, r.id, r.trace.lifetimeID, jobSeq)
}

func (r *credentialRoot) addProgressWaiter(jobID string, mon credentialProgressRecorder) func() {
	if r == nil || mon == nil || jobID == "" {
		return func() {}
	}
	r.waiters.mu.Lock()
	r.waiters.nextID++
	id := r.waiters.nextID
	if r.waiters.entries == nil {
		r.waiters.entries = make(map[uint64]credentialProgressWaiter)
	}
	r.waiters.entries[id] = credentialProgressWaiter{jobID: jobID, mon: mon}
	r.waiters.mu.Unlock()
	return func() {
		r.waiters.mu.Lock()
		delete(r.waiters.entries, id)
		r.waiters.mu.Unlock()
	}
}

func (r *credentialRoot) notifyWorkUnit(jobSeq uint64, totalCompleted int64) {
	if r == nil || jobSeq == 0 || totalCompleted <= 0 {
		return
	}
	jobID := r.joinedJobID(jobSeq)
	r.waiters.mu.Lock()
	if len(r.waiters.entries) == 0 {
		r.waiters.mu.Unlock()
		return
	}
	targets := make([]credentialProgressWaiter, 0, len(r.waiters.entries))
	for _, w := range r.waiters.entries {
		if w.jobID == jobID {
			targets = append(targets, w)
		}
	}
	r.waiters.mu.Unlock()
	for _, w := range targets {
		w.mon.RecordCumulativeWork(jobID, totalCompleted)
	}
}

func waitModeForCall(ctx context.Context, kicked bool, owner credentialJobOwner) string {
	callerID := observability.CallIdentityFromContext(ctx).CallID
	if kicked || (callerID != "" && owner.callID == callerID) {
		return "owner"
	}
	return "waiter"
}

// credentialStepStats holds live counters and timing breakdown for one step.
type credentialStepStats struct {
	enumerations atomic.Int64
	directories  atomic.Int64
	candidates   atomic.Int64
	bytes        atomic.Int64
	seedNS       atomic.Int64
	harvestNS    atomic.Int64
	lockWaitNS   atomic.Int64
}

// credentialStepCounts holds work counts for one credential root step.
type credentialStepCounts struct {
	Enumerations int64
	Directories  int64
	Candidates   int64
	Bytes        int64
}

// credentialStepTimings holds duration breakdowns in milliseconds for one step.
type credentialStepTimings struct {
	SeedMS            int64
	HarvestMS         int64
	LockWaitMS        int64
	PublicationWaitMS int64
	DurationMS        int64
}

// credentialStepRecord is the immutable diagnostic record for one root step.
type credentialStepRecord struct {
	Phase                    credentialStepPhase
	ProjectID                string
	RootID                   string
	Stream                   string
	TriggerStream            string
	JobSeq                   uint64
	StepNumber               uint64
	OwnerCallID              string
	OwnerRole                string
	InputEpoch               uint64
	StartEpoch               uint64
	EndEpoch                 uint64
	EpochBootID              string
	CredInputEpoch           uint64
	CredEndEpoch             uint64
	CredEpochBootID          string
	Coverage                 string
	CoverageCause            credentialStepCause
	ProducerReason           credentialProducerReason
	SelectedScope            string
	FullFlag                 bool
	EarliestRepresentedEpoch uint64
	OpeningEpoch             uint64
	QueueSize                int
	OldestAgeMS              int64
	DiscardedPreCut          int
	ScopeCount               int
	ScopeMaxDepth            int
	RootIncluded             bool
	Counts                   credentialStepCounts
	Timings                  credentialStepTimings
	// DirectoriesVisited and CredentialFilesRead count the root's work since
	// the step began, including work its waiters observed live.
	DirectoriesVisited  int64
	CredentialFilesRead int64
	Result              observability.PhaseResult
}

func (r credentialStepRecord) slogAttrs() []any {
	return []any{
		"project_id", r.ProjectID,
		"root_id", r.RootID,
		"stream", r.Stream,
		"trigger_stream", r.TriggerStream,
		"job_seq", r.JobSeq,
		"step_number", r.StepNumber,
		"owner_call_id", r.OwnerCallID,
		"owner_role", r.OwnerRole,
		"input_epoch", r.InputEpoch,
		"start_epoch", r.StartEpoch,
		"end_epoch", r.EndEpoch,
		"epoch_boot_id", r.EpochBootID,
		"cred_input_epoch", r.CredInputEpoch,
		"cred_end_epoch", r.CredEndEpoch,
		"cred_epoch_boot_id", r.CredEpochBootID,
		"coverage", r.Coverage,
		"coverage_cause", string(r.CoverageCause),
		"producer_reason", string(r.ProducerReason),
		"selected_scope", r.SelectedScope,
		"full", r.FullFlag,
		"earliest_represented_epoch", r.EarliestRepresentedEpoch,
		"opening_epoch", r.OpeningEpoch,
		"queue_size", r.QueueSize,
		"oldest_age_ms", r.OldestAgeMS,
		"discarded_pre_cut", r.DiscardedPreCut,
		"scope_count", r.ScopeCount,
		"scope_max_depth", r.ScopeMaxDepth,
		"root_included", r.RootIncluded,
		"enumerations", r.Counts.Enumerations,
		"directories", r.Counts.Directories,
		"credential_candidates", r.Counts.Candidates,
		"credential_bytes", r.Counts.Bytes,
		"seed_ms", r.Timings.SeedMS,
		"harvest_ms", r.Timings.HarvestMS,
		"publication_wait_ms", r.Timings.PublicationWaitMS,
	}
}

func classifySelectedScope(full bool, paths []string, isPubWait bool) (scope string, count, maxDepth int, rootIncluded bool) {
	if isPubWait {
		return scopePublicationWait, 0, 0, false
	}
	if full {
		return scopeWholeWalk, 1, 0, true
	}
	if len(paths) == 0 {
		return scopeEpochOnly, 0, 0, false
	}
	count = len(paths)
	for _, raw := range paths {
		clean := filepath.ToSlash(filepath.Clean(raw))
		if clean == "." || clean == "" {
			rootIncluded = true
			continue
		}
		depth := strings.Count(clean, "/") + 1
		if depth > maxDepth {
			maxDepth = depth
		}
	}
	// A scope of dot is always reported as a whole walk even when the scheduler selected a delta.
	if rootIncluded {
		return scopeWholeWalk, count, maxDepth, true
	}
	return scopeDelta, count, maxDepth, false
}

func coverageEnum(cov repochange.CredentialWatchCoverage) string {
	if cov.Complete {
		return coverageComplete
	}
	return coverageIncomplete
}

func producerReasonForEvent(ev repochange.Event) credentialProducerReason {
	switch ev.Kind {
	case repochange.IndexChanged:
		return reasonIndexOnly
	case repochange.HeadMoved:
		return reasonHeadMoved
	case repochange.WorktreeChanged:
		return worktreeProducerReason(ev)
	}
	return reasonUnknown
}

// worktreeProducerReason classifies the producer of a worktree change.
func worktreeProducerReason(ev repochange.Event) credentialProducerReason {
	if ev.DebounceCollapsed {
		return credentialProducerReason(repochange.CauseDebounceCollapse)
	}
	if ev.ProducerCause != "" && ev.ProducerCause != repochange.CauseUnknown {
		return credentialProducerReason(ev.ProducerCause)
	}
	if ev.OpenedEpoch != 0 {
		return credentialProducerReason(repochange.CauseOpeningBind)
	}
	hasResync := false
	for _, ch := range ev.Changes {
		if ch.Kind == repochange.WorktreeChangeResync {
			hasResync = true
			break
		}
	}
	switch ev.Source {
	case repochange.SourceWatcher:
		if hasResync {
			return credentialProducerReason(repochange.CauseWatcherResync)
		}
		return reasonWatcherEvent
	case repochange.SourceMutation:
		if hasResync {
			return credentialProducerReason(repochange.CauseMutationResync)
		}
		return reasonMutationEvent
	case repochange.SourceGitHost:
		return reasonGitHostEvent
	case repochange.SourceTTL:
		return reasonTTLEvent
	default:
		if hasResync {
			return reasonResync
		}
		return reasonUnknown
	}
}

func callIdentityForWait(ctx context.Context, wait tools.CredentialWait) observability.CallIdentity {
	id := observability.CallIdentityFromContext(ctx)
	if wait.SessionID != "" && id.SessionID == "" {
		id.SessionID = wait.SessionID
	}
	if wait.Role != "" {
		id.Role = wait.Role
	}
	return id
}

func (i *credentialIndex) recordStep(ctx context.Context, rec credentialStepRecord) {
	i.steps(ctx, rec)
}

// credentialStepPhase names what a step record describes in diagnostics.
type credentialStepPhase string

const (
	credentialPhaseBuild           credentialStepPhase = "credential_build"
	credentialPhasePublicationWait credentialStepPhase = "credential_publication_wait"
	credentialPhaseAdvance         credentialStepPhase = "credential_advance"
)

// logCredentialStep is the single diagnostic emission of a step record.
func logCredentialStep(ctx context.Context, rec credentialStepRecord) {
	slog.DebugContext(ctx, "credential index phase", append([]any{
		"phase", string(rec.Phase), "result", string(rec.Result), "failed", rec.Result != observability.PhaseResultOK,
		"build_ms", rec.Timings.DurationMS, "directories_visited", rec.DirectoriesVisited, "credential_files_read", rec.CredentialFilesRead,
	}, rec.slogAttrs()...)...)
}

func (i *credentialIndex) newWaitSpan(ctx context.Context, root *credentialRoot, kicked bool, owner credentialJobOwner, stepSeq uint64, joinedJobID string) *observability.PhaseSpan {
	waitMode := waitModeForCall(ctx, kicked, owner)
	phaseOwner := observability.PhaseOwner{JobSeq: owner.jobSeq, CallID: owner.callID, Role: observability.CallRole(owner.role), JoinedJob: joinedJobID}
	_, span := observability.BeginBlockingPhase(ctx, observability.PhaseCredentialWait, phaseOwner, func() []any {
		i.mu.Lock()
		curOwner := root.trace.owner
		curStep := root.trace.stepSeq
		qSize := root.pending.len() + root.credPending.len()
		i.mu.Unlock()
		return []any{
			"joined_job_id", root.joinedJobID(curOwner.jobSeq),
			"owner_job_seq", curOwner.jobSeq,
			"owner_step_seq", curStep,
			"owner_call_id", curOwner.callID,
			"owner_role", curOwner.role,
			"directories", root.directories.Load(),
			"credential_candidates", root.credentialFiles.Load(),
			"queue_size", qSize,
		}
	},
		"project_id", root.projectID,
		"root_id", root.id,
		"wait_mode", waitMode,
		"initial_owner_job_seq", owner.jobSeq,
		"initial_owner_call_id", owner.callID,
		"initial_owner_role", owner.role,
		"owner_step_seq", stepSeq,
	)
	return span
}

func endWaitSpan(span *observability.PhaseSpan, withdrawn bool, err error) {
	if span == nil {
		return
	}
	switch {
	case withdrawn:
		span.EndWithResult(observability.PhaseResultWithdrawn, nil)
	case err != nil:
		span.End(err)
	default:
		span.EndWithResult(observability.PhaseResultOK, nil)
	}
}

func (root *credentialRoot) makeStep(epoch repochange.Epoch, full bool, paths []string, pub <-chan struct{}, cov repochange.CredentialWatchCoverage, cause credentialStepCause, reason credentialProducerReason, earliest, opening uint64, qSize int, oldestMS int64, discardedPreCut int) credentialStep {
	root.trace.stepSeq++
	scope, count, maxDepth, rootInc := classifySelectedScope(full, paths, pub != nil)
	return credentialStep{
		epoch: epoch, full: full, paths: paths, publication: pub,
		inputEpoch: root.epoch, earliestEpoch: earliest, openingEpoch: opening,
		coverage: cov, coverageCause: cause, producerReason: reason,
		selectedScope: scope, scopeCount: count, scopeMaxDepth: maxDepth, rootIncluded: rootInc,
		queueSize: qSize, oldestAgeMS: oldestMS, discardedPreCut: discardedPreCut,
		jobSeq: root.trace.owner.jobSeq, stepNumber: root.trace.stepSeq,
		ownerCallID: root.trace.owner.callID, ownerRole: root.trace.owner.role,
	}
}

func (root *credentialRoot) makeCredentialStep(credEpoch repochange.Epoch, paths []string, pub <-chan struct{}, cov repochange.CredentialWatchCoverage, cause credentialStepCause, reason credentialProducerReason, earliest, opening uint64, qSize int, oldestMS int64, discardedPreCut int) credentialStep {
	root.trace.stepSeq++
	scope, count, maxDepth, rootInc := classifySelectedScope(false, paths, pub != nil)
	return credentialStep{
		credEpoch: credEpoch, credInputEpoch: root.credEpoch, isCredStream: true, triggerStream: "credential", paths: paths, publication: pub,
		inputEpoch: root.credEpoch, earliestEpoch: earliest, openingEpoch: opening,
		coverage: cov, coverageCause: cause, producerReason: reason,
		selectedScope: scope, scopeCount: count, scopeMaxDepth: maxDepth, rootIncluded: rootInc,
		queueSize: qSize, oldestAgeMS: oldestMS, discardedPreCut: discardedPreCut,
		jobSeq: root.trace.owner.jobSeq, stepNumber: root.trace.stepSeq,
		ownerCallID: root.trace.owner.callID, ownerRole: root.trace.owner.role,
	}
}

func (step credentialStep) streamName() string {
	if step.isCredStream {
		return "credential"
	}
	if step.full {
		return "both"
	}
	return "shared"
}

func (step credentialStep) triggerStreamName() string {
	if step.triggerStream != "" {
		return step.triggerStream
	}
	if step.isCredStream {
		return "credential"
	}
	return "shared"
}

func (step credentialStep) endEpoch() repochange.Epoch {
	if step.isCredStream {
		return step.credEpoch
	}
	return step.epoch
}

func (i *credentialIndex) awaitPublication(ctx context.Context, root *credentialRoot, step credentialStep) {
	pubStarted := i.now()
	_, pubSpan := observability.BeginBlockingPhase(ctx, observability.PhaseCredentialPublicationWait, observability.PhaseOwner{}, nil,
		"project_id", root.projectID, "root_id", root.id, "stream", step.streamName(),
		"job_seq", step.jobSeq, "step_number", step.stepNumber,
		"input_epoch", step.inputEpoch.Value, "producer_reason", string(step.producerReason),
	)
	var pubErr error
	select {
	case <-step.publication:
	case <-ctx.Done():
		pubErr = ctx.Err()
	}
	pubMS := max(int64(0), i.now().Sub(pubStarted).Milliseconds())
	pubSpan.End(pubErr, "publication_wait_ms", pubMS)
	rec := step.toRecord(root, nil, pubMS, pubErr, pubMS)
	rec.Phase = credentialPhasePublicationWait
	i.recordStep(ctx, rec)
}

func (step credentialStep) toRecord(root *credentialRoot, stats *credentialStepStats, pubMS int64, err error, durMS int64) credentialStepRecord {
	end := step.endEpoch()
	rec := credentialStepRecord{
		Phase:     credentialPhaseBuild,
		ProjectID: root.projectID, RootID: root.id, Stream: step.streamName(), TriggerStream: step.triggerStreamName(),
		JobSeq: step.jobSeq, StepNumber: step.stepNumber,
		OwnerCallID: step.ownerCallID, OwnerRole: step.ownerRole,
		InputEpoch: step.inputEpoch.Value, StartEpoch: step.inputEpoch.Value,
		EndEpoch: end.Value, EpochBootID: end.BootID,
		CredInputEpoch: step.credInputEpoch.Value, CredEndEpoch: step.credEpoch.Value, CredEpochBootID: step.credEpoch.BootID,
		Coverage: coverageEnum(step.coverage), CoverageCause: step.coverageCause,
		ProducerReason: step.producerReason, SelectedScope: step.selectedScope,
		FullFlag: step.full, EarliestRepresentedEpoch: step.earliestEpoch,
		OpeningEpoch: step.openingEpoch, QueueSize: step.queueSize,
		OldestAgeMS: step.oldestAgeMS, DiscardedPreCut: step.discardedPreCut, ScopeCount: step.scopeCount,
		ScopeMaxDepth: step.scopeMaxDepth, RootIncluded: step.rootIncluded,
		Timings: credentialStepTimings{PublicationWaitMS: pubMS, DurationMS: durMS},
		Result:  stepResult(err),
	}
	if rec.EpochBootID == "" {
		rec.EpochBootID = step.inputEpoch.BootID
	}
	if stats != nil {
		rec.Counts = credentialStepCounts{
			Enumerations: stats.enumerations.Load(),
			Directories:  stats.directories.Load(),
			Candidates:   stats.candidates.Load(),
			Bytes:        stats.bytes.Load(),
		}
		rec.Timings.SeedMS = stats.seedNS.Load() / int64(time.Millisecond)
		rec.Timings.HarvestMS = stats.harvestNS.Load() / int64(time.Millisecond)
		rec.Timings.LockWaitMS = stats.lockWaitNS.Load() / int64(time.Millisecond)
	}
	return rec
}

// startBuildSpan opens the step's phase span. The step's attributes are
// emitted once, by its record when it settles.
func (i *credentialIndex) startBuildSpan(ctx context.Context, root *credentialRoot, step credentialStep, stats *credentialStepStats) (context.Context, *observability.PhaseSpan) {
	owner := observability.PhaseOwner{CallID: step.ownerCallID, Role: observability.CallRole(step.ownerRole)}
	return observability.BeginBlockingPhase(ctx, observability.PhaseCredentialStep, owner, func() []any {
		return []any{
			"enumerations", stats.enumerations.Load(), "directories", stats.directories.Load(),
			"credential_candidates", stats.candidates.Load(), "credential_bytes", stats.bytes.Load(),
		}
	}, "project_id", root.projectID, "root_id", root.id, "job_seq", step.jobSeq, "step_number", step.stepNumber)
}
