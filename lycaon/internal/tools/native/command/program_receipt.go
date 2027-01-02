package command

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ProgramBackgroundJob carries the session handle and output cursor for an unjoined job.
type ProgramBackgroundJob struct {
	Handle       string           `json:"handle"`
	OutputCursor int64            `json:"output_cursor"`
	NextCalls    []toolreach.Call `json:"next_calls,omitempty"`
}

// UnlistedExternalProcessWrites marks writes made by an external process the
// program launched; the host lists only the file changes its own operations made.
const UnlistedExternalProcessWrites = "external_process_writes"

// ProgramOutcome is the command tool's result for a settled program.
type ProgramOutcome struct {
	Outcome                  string                           `json:"outcome,omitempty"`
	ProgramID                string                           `json:"program_id"`
	DetailRef                string                           `json:"detail_ref"`
	State                    api.CommandProgramState          `json:"state"`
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
	// Resume is how to continue an interrupted program from where it waited.
	Resume *commandprogram.Resume `json:"resume,omitempty"`
	// SourceWindow is the observation window of a program that launched an
	// external process.
	SourceWindow *hostcmd.SourceWindow `json:"source_window,omitempty"`
	// SettledProcesses counts live processes the host ended when the launch
	// settled after the command's own process exited.
	SettledProcesses int `json:"settled_processes,omitempty"`
	toolcontract.LaunchDrafts
	WaitedJobs
	UnstartedPrograms
	SignaledPrograms
}

// programOutcomeFacts carries host-only settlement facts alongside a
// ProgramOutcome without expanding its JSON contract.
type programOutcomeFacts struct {
	hasAdmittedActivity bool
	hasLostFailure      bool
	verdictUnreadable   bool
}

// WaitedJobs reports the jobs whose end a program waited for and how many did
// not fit in the result.
type WaitedJobs struct {
	EndedJobs        []ProgramEndedJob `json:"ended_jobs,omitempty"`
	OmittedEndedJobs int               `json:"omitted_ended_jobs,omitempty"`
}

// UnstartedPrograms names programs that failed to start because their command
// word held unset variables, and how many did not fit in the result.
type UnstartedPrograms struct {
	NotStarted        []tools.UnstartedProgram `json:"not_started,omitempty"`
	OmittedNotStarted int                      `json:"omitted_not_started,omitempty"`
}

// SignaledPrograms lists what kill and pkill signaled. The end of those
// programs is not part of the result.
type SignaledPrograms struct {
	Signaled        []tools.SignaledProgram `json:"signaled,omitempty"`
	OmittedSignaled int                     `json:"omitted_signaled,omitempty"`
}

// ProgramRefusal is a typed host refusal at the program's stop point with its
// rendered feedback.
type ProgramRefusal struct {
	Code            string                                       `json:"code"`
	Feedback        string                                       `json:"feedback"`
	Details         map[string]any                               `json:"details,omitempty"`
	DeliveryFailure *toolexecution.ProgramRefusalDeliveryFailure `json:"delivery_failure,omitempty"`
}

// Verification scopes: the whole program, or what its verify commands judged.
const (
	verificationScopeProgram = "program"
	verificationScopeCheck   = "check"
)

// ProgramVerification is the verdict of a program's checks, and the decision on
// the progress row they answer.
type ProgramVerification struct {
	Scope       string `json:"scope"`
	ProgramID   string `json:"program_id"`
	SourceRef   string `json:"source_ref"`
	Verdict     string `json:"verdict"`
	ObjectiveID string `json:"objective_id,omitempty"`
	Decision    string `json:"decision,omitempty"`
	// RunDisposition is related when what ran was not the row's declared check.
	RunDisposition string `json:"run_disposition,omitempty"`
	// SourceChanged reports that files changed while the checks ran.
	SourceChanged bool `json:"source_changed,omitempty"`
	// OnlyChangedRecords reports that the checked commands only changed the
	// session's own records, so nothing was checked.
	OnlyChangedRecords bool `json:"only_changed_records,omitempty"`
}

// ProgramExecutionOutcome identifies a child without repeating its output body.
type ProgramExecutionOutcome struct {
	EvidenceKind      string                         `json:"evidence_kind,omitempty"`
	ExecutionID       string                         `json:"execution_id"`
	SourceUnitID      string                         `json:"source_unit_id"`
	Span              toolcontract.SourceSpan        `json:"span"`
	State             api.CommandExecutionState      `json:"state"`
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

// receiptNonzeroExecutions is how many nonzero child executions a program
// receipt lists before it counts the rest as omitted.
const receiptNonzeroExecutions = 4

// These bound what a receipt says of signaled programs and of programs that did
// not start.
const (
	receiptUnstartedPrograms = 4
	receiptSignaledPrograms  = 8
	signaledCommandBytes     = 120
)

// receiptFacts are the receipt fields settlement knows before it publishes
// the program's outputs, so the receipt is fitted with them in place.
type receiptFacts struct {
	refusal       *ProgramRefusal
	cpuUnmeasured bool
	resume        *commandprogram.Resume
	sourceWindow  *hostcmd.SourceWindow
	drafts        toolcontract.LaunchDrafts
	unlisted      []string
	signaled      []tools.SignaledProgram
	notStarted    []tools.UnstartedProgram
	// endedJobs are the jobs the program waited for. Of omittedEnded more, the
	// result has neither the output nor the room to tell.
	endedJobs    []ProgramEndedJob
	omittedEnded int
	// verified reserves the verification verdict a settled verification run
	// states after publication.
	verified bool
	checks   *programChecks
	// backgroundJobs reserves the handoffs of jobs the call leaves running,
	// which are registered once the call returns.
	backgroundJobs []ProgramBackgroundJob
}

func (f receiptFacts) apply(out *ProgramOutcome) {
	out.Refusal = f.refusal
	out.CPUTimeUnmeasured = f.cpuUnmeasured
	out.Resume = f.resume
	out.SourceWindow = f.sourceWindow
	out.LaunchDrafts = f.drafts
	out.UnlistedEffects = f.unlisted
	shown := min(len(f.signaled), receiptSignaledPrograms)
	out.Signaled, out.OmittedSignaled = f.signaled[:shown:shown], len(f.signaled)-shown
	out.EndedJobs, out.OmittedEndedJobs = f.endedJobs, f.omittedEnded
	shown = min(len(f.notStarted), receiptUnstartedPrograms)
	out.NotStarted, out.OmittedNotStarted = f.notStarted[:shown:shown], len(f.notStarted)-shown
}

// reserveVerification states the widest verdict a verification run can
// settle with, so the delivered verdict never outgrows the fitted receipt.
func (f receiptFacts) reserveVerification(out *ProgramOutcome) {
	if !f.verified {
		return
	}
	out.Outcome = widest(api.AllVerificationObservedVerdictValues())
	out.Verification = f.checks.verification(out.ProgramID, out.Outcome, api.VerificationDecision(widest(api.AllVerificationDecisionValues())))
	out.Verification.SourceChanged, out.Verification.OnlyChangedRecords = true, true
}

func widest[T ~string](values []T) string {
	var out string
	for _, value := range values {
		if len(value) > len(out) {
			out = string(value)
		}
	}
	return out
}

func programVerification(programID, verdict string) *ProgramVerification {
	return &ProgramVerification{Scope: verificationScopeProgram, ProgramID: programID, SourceRef: invocation.ProgramSourceReference(programID), Verdict: verdict}
}

// share is the inline budget the changed files take from total beside present
// output streams: their encoded paths, at most an equal share with each stream.
func (f changedFiles) share(total, present int) int {
	if f.empty() {
		return 0
	}
	encoded, err := literaljson.Marshal(f.paths)
	if err != nil {
		return total / (present + 1)
	}
	return min(len(encoded), total/(present+1))
}

// fitReceipt fits the assembled receipt, with the verdict and background job
// handoffs settlement adds later reserved, to the command output budget. Inline
// stream windows shrink until the receipt fits with the changed files overflow
// pointer reserved; the changed files then keep the longest prefix that fits.
// Stream windows are refitted whether or not there are changed files, since
// JSON escaping alone can push the receipt over budget.
func fitReceipt(ctx context.Context, run *programRun, staged screenedProgramOutputs, assembled ProgramOutcome, files changedFiles, facts receiptFacts) (ProgramOutcome, error) {
	budget := CommandOutputBudget(run.tc.Host.ModelContextWindow)
	out := assembled
	facts.reserveVerification(&out)
	out.BackgroundJobs = facts.backgroundJobs
	populateOutcomeStreams(&out, staged)
	fits := func(o ProgramOutcome) (bool, error) {
		probe := o
		if !files.empty() {
			probe.OmittedChangedFiles = max(1, files.total)
			probe.ChangedFilesPath = files.listPath
			probe.ChangedFilesTruncated = true
		}
		encoded, err := literaljson.Marshal(probe)
		return len(encoded) <= budget, err
	}
	if err := shrinkStreamWindows(ctx, run, staged, &out, fits); err != nil {
		return ProgramOutcome{}, err
	}
	return fitChangedFiles(out, files.paths, files.omitted(), files.incomplete, budget, files.listPath)
}

// shrinkStreamWindows finds the largest combined inline stream budget whose
// receipt fits, re-windowing each stream from its retained sample.
func shrinkStreamWindows(ctx context.Context, run *programRun, staged screenedProgramOutputs, out *ProgramOutcome, fits func(ProgramOutcome) (bool, error)) error {
	if ok, err := fits(*out); err != nil || ok || len(staged) == 0 {
		return err
	}
	var stdoutTotal, stderrTotal int
	currentBudget := 0
	for _, s := range staged {
		currentBudget += s.budget
		if s.name == "stdout" {
			stdoutTotal = int(s.window.TotalBytes)
		} else {
			stderrTotal = int(s.window.TotalBytes)
		}
	}
	applyStreamBudget := func(budget int) error {
		outB, errB := splitStreamBudgets(budget, stdoutTotal, stderrTotal)
		for i := range staged {
			b := errB
			if staged[i].name == "stdout" {
				b = outB
			}
			if err := reWindowProgramStream(ctx, run, &staged[i], max(b, 1)); err != nil {
				return err
			}
		}
		populateOutcomeStreams(out, staged)
		return nil
	}
	minBudget := len(staged)
	lo, hi := minBudget, max(minBudget, currentBudget)
	best := minBudget
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if err := applyStreamBudget(mid); err != nil {
			return err
		}
		ok, err := fits(*out)
		if err != nil {
			return err
		}
		if ok {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return applyStreamBudget(best)
}

// applyChangedFiles states the fitted changed files on the delivered receipt.
func applyChangedFiles(out, fitted ProgramOutcome) ProgramOutcome {
	out.ChangedFiles = fitted.ChangedFiles
	out.OmittedChangedFiles = fitted.OmittedChangedFiles
	out.ChangedFilesPath = fitted.ChangedFilesPath
	out.ChangedFilesTruncated = fitted.ChangedFilesTruncated
	return out
}

// fitChangedFiles keeps the longest prefix of effects in effect order whose
// actual serialized JSON receipt bytes (including JSON escaping and overflow
// metadata when truncated) fit within budget. preOmitted carries any overflow
// already spilled past tools.MaxChangedFiles; incomplete marks a list the
// host could not record whole, which is always stated as truncated. When even
// a zero-prefix overflow receipt exceeds budget, it degrades overflow fields so
// the serialized outcome still respects budget whenever base itself fits.
func fitChangedFiles(base ProgramOutcome, effects []string, preOmitted int, incomplete bool, budget int, effectsPath string) (ProgramOutcome, error) {
	if len(effects) == 0 && preOmitted == 0 && !incomplete {
		return base, nil
	}
	if preOmitted == 0 && !incomplete {
		full := base
		full.ChangedFiles = effects
		encoded, err := literaljson.Marshal(full)
		if err != nil {
			return ProgramOutcome{}, err
		}
		if len(encoded) <= budget {
			return full, nil
		}
	}

	candidate := func(prefixLen int) ProgramOutcome {
		c := base
		if prefixLen > 0 {
			c.ChangedFiles = effects[:prefixLen]
		}
		c.OmittedChangedFiles = preOmitted + (len(effects) - prefixLen)
		c.ChangedFilesPath = effectsPath
		c.ChangedFilesTruncated = true
		return c
	}

	zero := candidate(0)
	zeroBytes, err := literaljson.Marshal(zero)
	if err != nil {
		return ProgramOutcome{}, err
	}
	if len(zeroBytes) > budget {
		totalOmitted := preOmitted + len(effects)
		for _, fallback := range []ProgramOutcome{
			func() ProgramOutcome {
				c := base
				c.OmittedChangedFiles = totalOmitted
				c.ChangedFilesTruncated = true
				return c
			}(),
			func() ProgramOutcome {
				c := base
				c.ChangedFilesTruncated = true
				return c
			}(),
		} {
			b, err := literaljson.Marshal(fallback)
			if err != nil {
				return ProgramOutcome{}, err
			}
			if len(b) <= budget {
				return fallback, nil
			}
		}
		return base, nil
	}

	maxPrefix := len(effects) - 1
	if preOmitted > 0 || incomplete {
		maxPrefix = len(effects)
	}
	if maxPrefix < 0 {
		maxPrefix = 0
	}
	lo, hi := 0, maxPrefix
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		c := candidate(mid)
		b, err := literaljson.Marshal(c)
		if err != nil {
			return ProgramOutcome{}, err
		}
		if len(b) <= budget {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return candidate(best), nil
}

func populateOutcomeStreams(out *ProgramOutcome, staged screenedProgramOutputs) {
	out.Outputs = nil
	out.Truncated = false
	out.Stdout, out.StdoutRef = "", ""
	out.Stderr, out.StderrRef = "", ""
	for _, stream := range staged {
		window := stream.window
		if window.OutputPath != "" {
			out.Outputs = append(out.Outputs, window)
			out.Truncated = out.Truncated || window.Truncated
		}
		if stream.name == "stdout" {
			out.Stdout, out.StdoutRef = stream.inline, window.Ref
		} else {
			out.Stderr, out.StderrRef = stream.inline, window.Ref
		}
	}
}

// loss says how much of the program's output the receipt lacks.
func (o ProgramOutcome) loss() api.ResultLoss {
	for _, window := range o.Outputs {
		if window.Truncated || !window.Complete {
			return api.ResultCut
		}
	}
	return api.ResultWhole
}

// reWindowProgramStream derives a tighter window directly from the already
// retained output.sample without rereading the spill, clamping budget >= 1 so
// InlineBudgetBytes always satisfies delivery window validation.
func reWindowProgramStream(ctx context.Context, run *programRun, output *screenedProgramOutput, budget int) error {
	if budget < 1 {
		budget = 1
	}
	if err := output.deliver(ctx, run, output.sample.Shrink(budget)); err != nil {
		return err
	}
	output.budget = budget
	return nil
}

// Delivery limits describe saved bytes; they never rewrite execution outcomes.
func outputDeliveryLimit(err error) *api.CommandProgramOutputLimit {
	var spill *tooloutput.StreamSpillLimitError
	var memory *toolcontract.ProgramMemoryLimitError
	screen := captureprojection.ScreeningLimit(err)
	limit := &api.CommandProgramOutputLimit{Code: policycode.CommandLimitExceeded.String()}
	switch {
	case errors.As(err, &spill):
		limit.LimitID, limit.Maximum, limit.Observed = "spill_bytes", spill.Maximum, spill.Observed
	case errors.As(err, &memory):
		limit.LimitID, limit.Maximum, limit.Observed = memory.LimitID, memory.Maximum, memory.Observed
	case screen != nil:
		limit.LimitID, limit.Maximum, limit.Observed = screen.Resource, screen.Maximum, screen.Observed
		if screen.StreamVolume {
			limit.LimitID = "spill_bytes"
		}
	default:
		return nil
	}
	return limit
}

// EndedJobReport is what the host reported of a job's end. Line says only how it
// ended. WithOutput reports that Report holds the last
// bgprocess.ReportedOutputBytes of the output.
type EndedJobReport struct {
	Report, Line string
	WithOutput   bool
}

// ProgramEndedJob tells of a job whose end the program waited for. NextCalls read
// its output when Report does not hold all of it.
type ProgramEndedJob struct {
	Handle    string           `json:"handle"`
	Report    string           `json:"report,omitempty"`
	NextCalls []toolreach.Call `json:"next_calls,omitempty"`
	line      string
}

// endedJobs tells of each job that the program waited for. It leaves out a job
// for which it has neither all the output nor the place to read it, so its end
// stays owed.
func endedJobs(ctx context.Context, supervisor *ProgramSupervisor, run *programRun, handles []string) []ProgramEndedJob {
	session, reach := run.tc.Identity.SessionID, programRunOutputReach(ctx, run)
	jobs := make([]ProgramEndedJob, 0, len(handles))
	for _, handle := range handles {
		var ended EndedJobReport
		if supervisor.EndedJob != nil {
			var err error
			if ended, err = supervisor.EndedJob(ctx, session, handle); err != nil {
				slog.WarnContext(ctx, "how a job ended cannot be read", "session_id", session, "handle", handle, "error", err)
			}
		}
		job := ProgramEndedJob{Handle: handle, Report: ended.Report, line: ended.Line}
		written, known := writtenOutput(ctx, supervisor.Background, session, handle)
		if ended.Report == "" || !known || written > 0 && !(ended.WithOutput && written <= bgprocess.ReportedOutputBytes) {
			job.NextCalls = outputRead(reach, handle)
			if job.NextCalls == nil {
				continue
			}
		}
		jobs = append(jobs, job)
	}
	return jobs
}

// writtenOutput is the size of all output of a job, if the host still holds it.
func writtenOutput(ctx context.Context, background *bgprocess.Registry, session, handle string) (size int, known bool) {
	snapshot, err := background.Output.ReadCommandOutput(ctx, session, handle, 0)
	if err != nil || snapshot.Output.Truncated {
		return 0, false
	}
	for _, chunk := range snapshot.Output.Chunks {
		size += len(chunk.Text)
	}
	return size, true
}

// outputRead is the call that reads a job's output, or nothing when this turn
// cannot make it.
func outputRead(reach toolreach.Request, handle string) []toolreach.Call {
	if reach.RecordsDatabase(recordrelations.Output) == "" {
		return nil
	}
	read := schema.RecordRead(recordrelations.Output, map[string]string{"task_id": handle}, "end_offset", "text")
	if read == "" {
		return nil
	}
	call, ok := reach.RecordCall(read + " ORDER BY seq")
	if !ok {
		return nil
	}
	return []toolreach.Call{call}
}

// fitEndedJobs fits what the result tells of the jobs into limit: first the
// longest reports of jobs whose output can be read become a line, then the last
// jobs are left out.
func fitEndedJobs(jobs []ProgramEndedJob, limit int) []ProgramEndedJob {
	size := func(job ProgramEndedJob) int {
		encoded, err := literaljson.Marshal(job)
		if err != nil {
			return limit + 1
		}
		return len(encoded) + 1
	}
	fitted, total := slices.Clone(jobs), 0
	longest := make([]int, len(jobs))
	for i, job := range jobs {
		longest[i] = i
		total += size(job)
	}
	slices.SortStableFunc(longest, func(a, b int) int { return cmp.Compare(len(jobs[b].Report), len(jobs[a].Report)) })
	for _, i := range longest {
		if total <= limit {
			return fitted
		}
		if job := &fitted[i]; len(job.NextCalls) > 0 && len(job.line) < len(job.Report) {
			total -= size(*job)
			job.Report = job.line
			total += size(*job)
		}
	}
	for total > limit {
		last := len(fitted) - 1
		total -= size(fitted[last])
		fitted = fitted[:last]
	}
	return fitted
}
