package sessions

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

// credentialStepReason names why a step reads files.
type credentialStepReason string

const (
	reasonColdAdmit       credentialStepReason = "cold_admit"
	reasonDeliberateRetry credentialStepReason = "deliberate_retry"
	reasonTransientRepair credentialStepReason = "transient_repair"
	reasonProbeRecovered  credentialStepReason = "probe_recovered"
	reasonChangedOnDisk   credentialStepReason = "changed_on_disk"
)

func (r credentialStepReason) activity() api.CredentialIndexingStepReason {
	switch r {
	case reasonColdAdmit:
		return api.CredentialIndexingStepReasonColdAdmit
	case reasonChangedOnDisk:
		return api.CredentialIndexingStepReasonDeltaRefresh
	case reasonDeliberateRetry, reasonTransientRepair, reasonProbeRecovered:
		return api.CredentialIndexingStepReasonFullRefresh
	}
	return api.CredentialIndexingStepReasonFullRefresh
}

// credentialStepStats holds live counters and timing breakdown for one step.
type credentialStepStats struct {
	enumerations atomic.Int64
	directories  atomic.Int64
	candidates   atomic.Int64
	bytes        atomic.Int64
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
	HarvestMS  int64
	LockWaitMS int64
	DurationMS int64
}

// credentialStepRecord is the immutable diagnostic record for one root step.
type credentialStepRecord struct {
	ProjectID   string
	RootID      string
	JobSeq      uint64
	StepNumber  uint64
	OwnerCallID string
	OwnerRole   string
	Reason      credentialStepReason
	Full        bool
	// Paths is how many changed paths the step read.
	Paths   int
	Counts  credentialStepCounts
	Timings credentialStepTimings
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
		"job_seq", r.JobSeq,
		"step_number", r.StepNumber,
		"owner_call_id", r.OwnerCallID,
		"owner_role", r.OwnerRole,
		"reason", string(r.Reason),
		"full", r.Full,
		"paths", r.Paths,
		"enumerations", r.Counts.Enumerations,
		"directories", r.Counts.Directories,
		"credential_candidates", r.Counts.Candidates,
		"credential_bytes", r.Counts.Bytes,
		"harvest_ms", r.Timings.HarvestMS,
	}
}

func (root *credentialRoot) makeStep(full bool, paths []string, reason credentialStepReason) credentialStep {
	root.trace.stepSeq++
	return credentialStep{
		full: full, paths: paths, reason: reason,
		jobSeq: root.trace.owner.jobSeq, stepNumber: root.trace.stepSeq,
		ownerCallID: root.trace.owner.callID, ownerRole: root.trace.owner.role,
	}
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

func (i *credentialIndex) recordStep(ctx context.Context, rec credentialStepRecord) {
	i.steps(ctx, rec)
}

// logCredentialStep is the single diagnostic emission of a step record.
func logCredentialStep(ctx context.Context, rec credentialStepRecord) {
	slog.DebugContext(ctx, "credential index phase", append([]any{
		"phase", "credential_build", "result", string(rec.Result), "failed", rec.Result != observability.PhaseResultOK,
		"build_ms", rec.Timings.DurationMS, "directories_visited", rec.DirectoriesVisited, "credential_files_read", rec.CredentialFilesRead,
	}, rec.slogAttrs()...)...)
}

func (step credentialStep) toRecord(root *credentialRoot, stats *credentialStepStats, err error, durMS int64) credentialStepRecord {
	return credentialStepRecord{
		ProjectID: root.projectID, RootID: root.id,
		JobSeq: step.jobSeq, StepNumber: step.stepNumber,
		OwnerCallID: step.ownerCallID, OwnerRole: step.ownerRole,
		Reason: step.reason, Full: step.full, Paths: len(step.paths),
		Counts: credentialStepCounts{
			Enumerations: stats.enumerations.Load(),
			Directories:  stats.directories.Load(),
			Candidates:   stats.candidates.Load(),
			Bytes:        stats.bytes.Load(),
		},
		Timings: credentialStepTimings{
			HarvestMS:  stats.harvestNS.Load() / int64(time.Millisecond),
			LockWaitMS: stats.lockWaitNS.Load() / int64(time.Millisecond),
			DurationMS: durMS,
		},
		Result: stepResult(err),
	}
}
