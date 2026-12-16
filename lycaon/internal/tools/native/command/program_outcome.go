package command

import (
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProgramBackgroundJob carries the session handle, derived watch, and output cursor for an unjoined job.
type ProgramBackgroundJob struct {
	Handle        string                `json:"handle"`
	WatchHandle   string                `json:"watch_handle,omitempty"`
	WaitCondition *awaitstore.Condition `json:"wait_condition,omitempty"`
	OutputCursor  int64                 `json:"output_cursor"`
}

// UnlistedExternalProcessWrites marks writes made by an external process the
// program launched; the host lists only the file changes its own operations made.
const UnlistedExternalProcessWrites = "external_process_writes"

// ProgramOutcome is the command tool's result for a settled program.
type ProgramOutcome struct {
	ResultVersion            int                              `json:"result_version,omitempty"`
	Outcome                  string                           `json:"outcome,omitempty"`
	ProgramID                string                           `json:"program_id"`
	DetailRef                string                           `json:"detail_ref"`
	State                    string                           `json:"state"`
	Verification             *ProgramVerification             `json:"verification,omitempty"`
	BackgroundJobs           []ProgramBackgroundJob           `json:"background_jobs,omitempty"`
	NonzeroExecutions        []ProgramExecutionOutcome        `json:"nonzero_executions,omitempty"`
	OmittedNonzeroExecutions int                              `json:"omitted_nonzero_executions,omitempty"`
	Status                   int                              `json:"status"`
	StopCode                 string                           `json:"stop_code,omitempty"`
	Stdout                   string                           `json:"stdout"`
	Stderr                   string                           `json:"stderr"`
	StdoutRef                string                           `json:"stdout_ref,omitempty"`
	StderrRef                string                           `json:"stderr_ref,omitempty"`
	Outputs                  []api.CommandProgramOutputWindow `json:"outputs,omitempty"`
	OutputLimit              *api.CommandProgramOutputLimit   `json:"output_limit,omitempty"`
	Truncated                bool                             `json:"truncated,omitempty"`
	ExecutedChildren         int                              `json:"executed_children"`
	CompletedEffects         int                              `json:"completed_effects"`
	UncertainEffects         int                              `json:"uncertain_effects"`
	ChangedFiles             []string                         `json:"changed_files,omitempty"`
	OmittedChangedFiles      int                              `json:"omitted_changed_files,omitempty"`
	ChangedFilesPath         string                           `json:"changed_files_path,omitempty"`
	ChangedFilesTruncated    bool                             `json:"changed_files_truncated,omitempty"`
	// UnlistedEffects names the kinds of file change the program may have made
	// that changed_files does not list.
	UnlistedEffects []string `json:"unlisted_effects,omitempty"`
	NativeGaps      int      `json:"native_gaps,omitempty"`
	// CPUTimeUnmeasured marks a time report whose user and sys count native
	// operations as zero.
	CPUTimeUnmeasured bool `json:"cpu_time_unmeasured,omitempty"`
	ReplayAvailable   bool `json:"replay_available"`
	// Refusal is the host decision that stopped the program; the output and
	// status of every child that ran before it stay in this outcome.
	Refusal *ProgramRefusal `json:"refusal,omitempty"`
	// ProgressUpdate is the independently settled optional progress_update result.
	ProgressUpdate *ProgramProgressOutcome `json:"progress_update,omitempty"`
	// SourceWindow is the observation window of a program that launched an
	// external process.
	SourceWindow *hostcmd.SourceWindow `json:"source_window,omitempty"`
	// SettledProcesses counts live processes the host ended when the launch
	// settled after the command's own process exited.
	SettledProcesses int `json:"settled_processes,omitempty"`
	toolcontract.LaunchDrafts
	hasAdmittedActivity bool
}

// ProgramRefusal is a typed host refusal at the program's stop point with its
// rendered feedback.
type ProgramRefusal struct {
	Code            string                                       `json:"code"`
	Feedback        string                                       `json:"feedback"`
	Details         map[string]any                               `json:"details,omitempty"`
	DeliveryFailure *toolexecution.ProgramRefusalDeliveryFailure `json:"delivery_failure,omitempty"`
}

// ProgramVerification binds a verdict to the complete submitted program.
type ProgramVerification struct {
	Scope     string `json:"scope"`
	ProgramID string `json:"program_id"`
	SourceRef string `json:"source_ref"`
	Verdict   string `json:"verdict"`
}

// ProgramExecutionOutcome identifies a child without repeating its output body.
type ProgramExecutionOutcome struct {
	EvidenceKind      string                         `json:"evidence_kind,omitempty"`
	ExecutionID       string                         `json:"execution_id"`
	SourceUnitID      string                         `json:"source_unit_id"`
	Span              toolcontract.SourceSpan        `json:"span"`
	State             string                         `json:"state"`
	StatusCode        *int                           `json:"status_code,omitempty"`
	EffectCertainty   string                         `json:"effect_certainty,omitempty"`
	OwnerStarted      bool                           `json:"owner_started"`
	OwnerInvoked      bool                           `json:"owner_invoked"`
	OutputPublishable bool                           `json:"output_publishable"`
	DetailRef         string                         `json:"detail_ref"`
	Outputs           []ProgramExecutionOutput       `json:"outputs,omitempty"`
	Transport         *api.CommandExecutionTransport `json:"transport,omitempty"`
}

// ProgramExecutionOutput exposes retained diagnostics without copying their body.
type ProgramExecutionOutput struct {
	Stream     string `json:"stream"`
	Ref        string `json:"ref"`
	OutputPath string `json:"output_path"`
	SizeBytes  int64  `json:"size_bytes"`
	Complete   bool   `json:"complete"`
}
