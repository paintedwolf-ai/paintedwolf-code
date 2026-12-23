package sessions

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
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
	// Reasons named by the repository producer cause.
	reasonOpeningBind      credentialProducerReason = "opening_bind"
	reasonCoverageResync   credentialProducerReason = "coverage_resync"
	reasonMutationResync   credentialProducerReason = "mutation_resync"
	reasonWatcherOverflow  credentialProducerReason = "watcher_overflow"
	reasonWatcherDrop      credentialProducerReason = "watcher_drop"
	reasonWatcherResync    credentialProducerReason = "watcher_resync"
	reasonDebounceCollapse credentialProducerReason = "debounce_collapse"
	reasonMixed            credentialProducerReason = "mixed"
)

// producerReasonFromCause names the repository producer cause in this
// package's vocabulary.
func producerReasonFromCause(cause repochange.ProducerCause) credentialProducerReason {
	switch cause {
	case repochange.CauseOpeningBind:
		return reasonOpeningBind
	case repochange.CauseCoverageResync:
		return reasonCoverageResync
	case repochange.CauseMutationResync:
		return reasonMutationResync
	case repochange.CauseWatcherOverflow:
		return reasonWatcherOverflow
	case repochange.CauseWatcherDrop:
		return reasonWatcherDrop
	case repochange.CauseWatcherResync:
		return reasonWatcherResync
	case repochange.CauseDebounceCollapse:
		return reasonDebounceCollapse
	case repochange.CauseWatcherEvent:
		return reasonWatcherEvent
	case repochange.CauseMutationEvent:
		return reasonMutationEvent
	case repochange.CauseGitHostEvent:
		return reasonGitHostEvent
	case repochange.CauseTTLEvent:
		return reasonTTLEvent
	case repochange.CauseMixed:
		return reasonMixed
	case repochange.CauseUnknown:
		return reasonUnknown
	}
	return reasonUnknown
}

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
		return reasonDebounceCollapse
	}
	if ev.ProducerCause != "" && ev.ProducerCause != repochange.CauseUnknown {
		return producerReasonFromCause(ev.ProducerCause)
	}
	if ev.Opening.Epoch.Value != 0 {
		return reasonOpeningBind
	}
	hasResync := false
	for _, ch := range ev.Changes {
		if ch.Kind == repochange.WorktreeChangeResync {
			hasResync = true
			break
		}
	}
	sources := ev.Sources()
	if len(sources) > 1 {
		return reasonMixed
	}
	var source repochange.Source
	if len(sources) == 1 {
		source = sources[0]
	}
	switch source {
	case repochange.SourceWatcher:
		if hasResync {
			return reasonWatcherResync
		}
		return reasonWatcherEvent
	case repochange.SourceMutation:
		if hasResync {
			return reasonMutationResync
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
