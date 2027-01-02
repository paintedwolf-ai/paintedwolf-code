package processcontrol

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/observability/watchdiag"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// HandleCommandCompletion records a settled command and wakes a matching wait.
func (m *Service) HandleCommandCompletion(ctx context.Context, completion bgprocess.Completion) {
	if completion.ReleaseNotices != nil {
		defer completion.ReleaseNotices()
	}
	defer completion.IndexWatch.Release()
	if m != nil && m.commandEnded != nil {
		defer m.commandEnded(ctx, completion.ProjectID)
	}
	if m == nil || strings.TrimSpace(completion.SessionID) == "" {
		return
	}
	if !completion.TerminationReason.DeliversToSession() {
		return
	}
	if m.waits != nil {
		m.waits.WaitReportPending(ctx, completion.SessionID, completion.Handle)
	}
	sess, err := m.store.Get(ctx, completion.SessionID)
	// A continued program recorded its own run, with what its checks judged.
	if err == nil && sess != nil && len(completion.Stages) > 0 && completion.ProgramReceipt == nil &&
		(completion.OriginTool == verification.ProducerVerify || completion.OriginTool == verification.ProducerCommand) {
		m.Verification.RecordSourceRunTerminal(ctx, sess, completion.RunID, completion.OriginTool, tools.SourceRunCapture{
			CheckID: completion.ToolCallID, IsCheck: completion.IsCheck,
			Command: hostcmd.CommandLine(completion.Stages), ExitCode: completion.ExitCode,
			Verdict: verification.BackgroundOutcome(completion), Cwd: completion.Cwd,
			SourceRevision: completion.SourceRevision, SourceRootDigest: completion.SourceRootDigest,
			UserIntentID: completion.UserIntentID, WorkflowRunID: completion.WorkflowRunID,
			VerificationStart: toolsVerificationStart(completion.VerificationStart),
		}, completion.FinishedAt)
	}
	digest := CommandCompletionDigest(completion)
	if sess != nil {
		facts := guidance.ToolResultFacts{Confine: completion.Observation, IndexWatch: completion.IndexWatch}
		for _, raised := range completion.Feedback {
			if code, ok := policycode.Resolve(raised.Code); ok {
				facts = facts.WithFeedback(code, raised.Details, raised.Subject)
			}
		}
		digest = m.withPostToolGuidance(ctx, sess, completion.OriginTool, digest, facts)
	}
	if m.Background != nil {
		safe, err := m.Background.Output.ProjectCapturedText(ctx, completion.ProjectID, completion.RootSessionID, completion.SessionID, "command completion", digest)
		if err != nil {
			digest = fmt.Sprintf("handle=%s termination=%s exit_code=%d\nCommand details unavailable.", completion.Handle, completion.TerminationReason, completion.ExitCode)
		} else {
			digest = safe
		}
	}
	publishedAt := time.Now().UTC()
	handle := strings.TrimSpace(completion.Handle)
	occID := strings.TrimSpace(completion.RunID)
	if occID == "" {
		occID = "process_done:" + handle + ":" + completion.FinishedAt.UTC().Format(time.RFC3339Nano)
	}
	fact := watch.ProcessCompletionFact{
		OccurrenceID: occID,
		Handle:       handle,
		Outcome:      endOutcome(completion),
		Report:       digest,
	}
	if !completion.InterruptedByStop() {
		fact.Code = completion.ProgramStop.Code
	}
	published, tell := false, m.tellEnd(completion.SessionID, fact, anchor.Envelope{Subject: handle, CommandCompletionDigest: digest})
	m.recordOrHold(ctx, completion.SessionID, fact, func(ctx context.Context) error {
		if err := m.recordReport(ctx, completion.SessionID, completion.Attempt, fact, completion.FinishedAt, publishedAt); err != nil {
			return err
		}
		if !published {
			published = true
			observePublishedReport(ctx, completion, fact, publishedAt)
		}
		return tell(ctx)
	})
}

// endOutcome says how a command ended. Who stopped one is its termination. An
// end that came from outside the command, the host's own included, says nothing
// about its work, so only the command's own end or its time limit can fail it.
func endOutcome(completion bgprocess.Completion) awaitstore.Outcome {
	switch {
	case completion.TerminationReason.IsStopped():
		return awaitstore.OutcomeStopped
	case verification.BackgroundOutcome(completion) == api.SourceVerdictPassed:
		return awaitstore.OutcomeSatisfied
	}
	return awaitstore.OutcomeFailed
}

// tellEnd returns what tells the session's wait and watches of an end whose
// report is stored. It runs again after an error, but offers the end to a wait
// only once: a later wait reads the stored report when it starts.
func (m *Service) tellEnd(sessionID string, fact watch.ProcessCompletionFact, env anchor.Envelope) func(context.Context) error {
	offered := false
	return func(ctx context.Context) error {
		if !offered && m.nudges != nil {
			if _, err := m.nudges.EndProcessWait(ctx, sessionID, fact.Handle, env); err != nil {
				return err
			}
			offered = true
		}
		if m.watches == nil {
			return nil
		}
		_, err := m.watches.RecordProcessDone(ctx, sessionID, fact)
		return err
	}
}

func observePublishedReport(ctx context.Context, completion bgprocess.Completion, fact watch.ProcessCompletionFact, publishedAt time.Time) {
	observeProcessReportDelivery(completion.SessionID, fact.Handle, fact.OccurrenceID, completion.ToolCallID, publishedAt)
	awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
		SessionID:  completion.SessionID,
		ToolCallID: completion.ToolCallID,
		Handle:     fact.Handle,
		Tool:       completion.OriginTool,
		Phase:      "process_report_published",
		Outcome:    string(completion.TerminationReason),
		RecordedAt: publishedAt,
	})
}

func observeProcessReportDelivery(sessionID, handle, occID, evidenceRef string, publishedAt time.Time) {
	if !watchdiag.Enabled() {
		return
	}
	watchdiag.Observe(watchdiag.Observation{
		SessionID:   sessionID,
		Handle:      handle,
		ClockDomain: watchdiag.ClockDomainSystem,
		OwningSource: watchdiag.OwningSource{
			Component:   "processcontrol",
			Phase:       watchdiag.PhaseProcessReportPublished,
			ClockDomain: watchdiag.ClockDomainSystem,
			EvidenceRef: evidenceRef,
		},
		PublicationPhases: []watchdiag.PublicationPhaseFact{
			{
				SessionID:    sessionID,
				Handle:       handle,
				OccurrenceID: occID,
				Phase:        watchdiag.PhaseProcessReportPublished,
				RecordedAt:   publishedAt,
				ClockDomain:  watchdiag.ClockDomainSystem,
				OwningSource: watchdiag.OwningSource{
					Component:   "processcontrol",
					Phase:       watchdiag.PhaseProcessReportPublished,
					ClockDomain: watchdiag.ClockDomainSystem,
					EvidenceRef: evidenceRef,
				},
				EvidenceRef: evidenceRef,
			},
		},
	})
}

// refusalDelivery ties one offered refusal notice to the number of failures its
// text tells of, advancing the watermark only on ack or settled wait delivery.
type refusalDelivery struct {
	bg        *bgprocess.Registry
	sessionID string
	handle    string
	mu        sync.Mutex
	delivered int
}

func (d *refusalDelivery) recordRendered(failures int) {
	d.mu.Lock()
	d.delivered = max(d.delivered, failures)
	d.mu.Unlock()
}

func (d *refusalDelivery) Observe() {
	if d == nil || d.bg == nil {
		return
	}
	d.mu.Lock()
	told := d.delivered
	d.mu.Unlock()
	d.bg.Output.NoteFailuresTold(d.sessionID, d.handle, told)
}

func (d *refusalDelivery) Observed() bool {
	if d == nil || d.bg == nil {
		return false
	}
	// An ended job has its end to tell of them, and its agent may have stopped it.
	_, _, untold, ok := d.bg.RefusalObservation(d.sessionID, d.handle)
	return !ok || untold == 0
}

func (m *Service) refusalEnvelope(notice bgprocess.RefusalNotice) anchor.Envelope {
	delivery := &refusalDelivery{bg: m.Background, sessionID: notice.SessionID, handle: notice.Handle}
	return anchor.Envelope{
		Subject:     strings.TrimSpace(notice.Handle),
		Observation: delivery,
		CommandRefusal: func(renderCtx context.Context) string {
			return m.renderCommandRefusal(renderCtx, notice, delivery)
		},
	}
}

// NudgeUntoldProcessRefusal checks once after wait registration whether any
// watched command already has an untold failure of a refused program and, if so,
// ends the wait via the same path as a live notice.
func (m *Service) NudgeUntoldProcessRefusal(ctx context.Context, sessionID string, handles []string, anyProcess bool) {
	if m == nil || m.Background == nil || m.nudges == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	for _, handle := range m.awaitedJobs(sessionID, handles, anyProcess) {
		notice, ok := m.Background.UntoldRefusalNotice(sessionID, handle)
		if !ok {
			continue
		}
		ticket := m.nudges.NudgeProcessRefused(ctx, notice.SessionID, notice.Handle, m.refusalEnvelope(notice))
		if ticket == nil {
			continue
		}
		if state, _, ok := ticket.State(); ok {
			switch state {
			case api.WakeStateRoutedToWait, api.WakeStateQueued, api.WakeStateDeferred, api.WakeStateDelivered, api.WakeStateConsumed:
				return
			case api.WakeStateReceived, api.WakeStateHeld, api.WakeStateSkipped, api.WakeStateDenied, api.WakeStateDropped, api.WakeStateSuperseded:
				continue
			}
		}
	}
}

// awaitedJobs are the jobs a wait names, and all running ones if it takes any.
func (m *Service) awaitedJobs(sessionID string, handles []string, anyProcess bool) []string {
	jobs := append([]string(nil), handles...)
	if anyProcess {
		for _, job := range m.Background.ActiveJobs(sessionID) {
			if h := strings.TrimSpace(job.Handle); h != "" && !slices.Contains(jobs, h) {
				jobs = append(jobs, h)
			}
		}
	}
	return jobs
}

// RefusedWhileRunning says what the sandbox has refused the awaited jobs that
// still run when a wait for them reaches its deadline. A refusal can be why one
// has not ended.
func (m *Service) RefusedWhileRunning(sessionID string, handles []string, anyProcess bool) string {
	if m == nil || m.Background == nil {
		return ""
	}
	var reports []string
	for _, handle := range m.awaitedJobs(sessionID, handles, anyProcess) {
		obs, _, _, ok := m.Background.RefusalObservation(sessionID, handle)
		if !ok || len(obs.Refusals.Refusals) == 0 {
			continue
		}
		reports = append(reports, fmt.Sprintf("handle=%s state=running elapsed=%s", handle,
			m.Background.RunTime(sessionID, handle).Round(time.Millisecond))+sandboxRefusalLines(obs))
	}
	return strings.Join(reports, "\n")
}

// HandleCommandRefusal reports a refused program's failure in a job that goes on
// and wakes a matching process wait.
func (m *Service) HandleCommandRefusal(ctx context.Context, notice bgprocess.RefusalNotice) {
	if m == nil || strings.TrimSpace(notice.SessionID) == "" {
		return
	}
	env := m.refusalEnvelope(notice)
	if m.nudges != nil {
		if ticket := m.nudges.NudgeProcessRefused(ctx, notice.SessionID, notice.Handle, env); ticket != nil {
			if state, reason, ok := ticket.State(); ok {
				switch state {
				case api.WakeStateRoutedToWait, api.WakeStateQueued, api.WakeStateDeferred, api.WakeStateDelivered, api.WakeStateConsumed:
					return
				case api.WakeStateDropped:
					if reason == api.WakeReasonUserStopped || reason == api.WakeReasonSessionClosed {
						return
					}
				case api.WakeStateReceived, api.WakeStateHeld, api.WakeStateSkipped, api.WakeStateDenied, api.WakeStateSuperseded:
					// Not taken by a wait; fall through to queue guidance.
				default:
					return
				}
			}
		}
	}
	if m.Guidance == nil {
		return
	}
	m.Guidance.Emit(ctx, notice.SessionID, anchor.ProcessRefused, env)
}

// renderCommandRefusal says what the sandbox refused a running job. It is empty
// for one that has ended meanwhile: what its session has yet to learn of it, its
// end tells.
func (m *Service) renderCommandRefusal(ctx context.Context, notice bgprocess.RefusalNotice, delivery *refusalDelivery) string {
	obs, failures, untold, ok := m.Background.RefusalObservation(notice.SessionID, notice.Handle)
	if !ok || untold == 0 {
		return ""
	}
	delivery.recordRendered(failures)
	digest := commandRefusalDigest(notice, obs, m.Background.RunTime(notice.SessionID, notice.Handle))
	if m.store != nil && m.ToolPolicy != nil {
		if sess, err := m.store.Get(ctx, notice.SessionID); err == nil && sess != nil {
			digest = m.withPostToolGuidance(ctx, sess, notice.OriginTool, digest, guidance.ToolResultFacts{Confine: obs})
		}
	}
	return digest
}

// withPostToolGuidance appends the policy guidance the observation raises for
// the job's own tool.
func (m *Service) withPostToolGuidance(ctx context.Context, sess *api.Session, tool, digest string, facts guidance.ToolResultFacts) string {
	return m.ToolPolicy.AfterToolMessage(ctx, sess, tool, nil, digest, 0, facts)
}

const maxReportedCommandBytes = 1024

func CommandCompletionDigest(completion bgprocess.Completion) string {
	const (
		maxTailBytes    = bgprocess.ReportedOutputBytes
		maxCommandBytes = maxReportedCommandBytes
	)
	tail := truncateUTF8Tail(strings.TrimSpace(completion.Tail), maxTailBytes)
	finishedAt := completion.FinishedAt.UTC().Format(time.RFC3339Nano)
	digest := fmt.Sprintf(
		"handle=%s tool=%s mode=%s termination=%s exit_code=%d elapsed=%s finished_at=%s",
		completion.Handle, completion.OriginTool, completion.Mode,
		completion.TerminationReason, completion.ExitCode,
		completion.RunTime().Round(time.Millisecond), finishedAt,
	)
	if completion.PersonWait > 0 {
		digest += " awaited_approval=" + completion.PersonWait.Round(time.Millisecond).String()
	}
	if len(completion.Stages) > 0 {
		digest += "\ncommand=" + truncateUTF8Head(hostcmd.CommandLine(completion.Stages), maxCommandBytes)
	}
	if stop := completion.ProgramStop; completion.InterruptedByStop() {
		if stop.ChangesSaved > 0 {
			digest += fmt.Sprintf("\nchanges_saved=%d", stop.ChangesSaved)
		}
		if stop.JobsStopped > 0 {
			digest += fmt.Sprintf("\njobs_stopped=%d", stop.JobsStopped)
		}
	} else if stop.Code != "" {
		digest += "\nprogram_stop_code=" + stop.Code
		if stop.Feedback != "" {
			digest += "\n" + truncateUTF8Head(stop.Feedback, maxTailBytes)
		}
	}
	// Rendered feedback already names them.
	if rest := completion.ProgramStop.Unstarted; rest.Count > 0 && (completion.ProgramStop.Feedback == "" || completion.InterruptedByStop()) {
		digest += fmt.Sprintf("\nnot_started_count=%d not_started=%s", rest.Count, rest.First)
	}
	if receipt := completion.ProgramReceipt; receipt != nil {
		if receipt.ProgramID != "" {
			digest += "\nprogram_id=" + receipt.ProgramID
		}
		if receipt.StdoutRef != "" {
			digest += "\nstdout_ref=" + receipt.StdoutRef
		}
		if receipt.StderrRef != "" {
			digest += "\nstderr_ref=" + receipt.StderrRef
		}
		if receipt.EffectCertainty != "" {
			digest += "\neffect_certainty=" + receipt.EffectCertainty
		}
	}
	if completion.Failure != nil {
		digest += "\nexec_failure=" + string(completion.Failure.Kind) + ": " + truncateUTF8Head(completion.Failure.Detail, maxCommandBytes)
	}
	if completion.BoundaryRefusal != "" {
		digest += "\nboundary_refusal=" + completion.BoundaryRefusal
	}
	if len(completion.GuidanceCodes) > 0 {
		digest += "\ncodes=" + strings.Join(policycode.Strings(completion.GuidanceCodes), ",")
	}
	digest += sandboxRefusalLines(completion.Observation)
	digest += gitTransportLines(completion.Observation)
	if tail != "" {
		digest += "\ntail:\n" + tail
	}
	return digest
}

func commandRefusalDigest(notice bgprocess.RefusalNotice, obs confine.Observation, ran time.Duration) string {
	digest := fmt.Sprintf("handle=%s tool=%s mode=%s state=running elapsed=%s",
		notice.Handle, notice.OriginTool, notice.Mode, ran.Round(time.Millisecond))
	if len(notice.Stages) > 0 {
		digest += "\ncommand=" + truncateUTF8Head(notice.Stages[0].Command, maxReportedCommandBytes)
	}
	return digest + sandboxRefusalLines(obs)
}

// sandboxRefusalLines lists what the sandbox refused and any reporting gaps. What
// would permit it is named for an ended command, and only where the program that
// was refused failed.
func sandboxRefusalLines(obs confine.Observation) string {
	refusals := obs.Refusals
	if len(refusals.Refusals) == 0 && refusals.Witness == confine.WitnessKernel {
		return ""
	}
	var b strings.Builder
	if len(refusals.Refusals) > 0 {
		b.WriteString("\nsandbox_refusals:")
		var failed []confine.SandboxRefusal
		if !obs.Running {
			failed = obs.RefusedFailed.Refusals().Refusals
		}
		for _, r := range refusals.Refusals {
			fmt.Fprintf(&b, "\n- %s count=%d", r.Display(), r.Count)
			if !slices.ContainsFunc(failed, r.Same) {
				continue
			}
			b.WriteString(" recovery=" + string(r.Recovery))
			if r.Grant != "" {
				b.WriteString(" grant=" + r.Grant)
			}
		}
		if refusals.Lost {
			b.WriteString("\nsandbox_refusals_omitted=unknown")
		} else if len(refusals.Omitted) > 0 {
			fmt.Fprintf(&b, "\nsandbox_refusals_omitted=%d", len(refusals.Omitted))
		}
	}
	if refusals.Witness != "" && refusals.Witness != confine.WitnessKernel {
		b.WriteString("\nsandbox_refusal_witness=" + string(refusals.Witness))
	}
	return b.String()
}

func gitTransportLines(obs confine.Observation) string {
	if len(obs.GitTransports) == 0 {
		return ""
	}
	var b strings.Builder
	for _, tr := range obs.GitTransports {
		if tr.Cause == "" {
			continue
		}
		fmt.Fprintf(&b, "\ngit_transport=%s", tr.Cause)
		if tr.Stage != "" {
			b.WriteString(" stage=" + tr.Stage)
		}
		if tr.Destination != "" {
			b.WriteString(" destination=" + tr.Destination)
		}
		if tr.PolicyReason != "" {
			b.WriteString(" policy_reason=" + tr.PolicyReason)
		}
		if tr.ErrorClass != "" {
			b.WriteString(" error_class=" + tr.ErrorClass)
		}
	}
	return b.String()
}

func toolsVerificationStart(start hostcmd.VerificationStartSnapshot) tools.VerificationStartSnapshot {
	var rootGens map[string]uint64
	if len(start.RootSourceGenerations) > 0 {
		rootGens = make(map[string]uint64, len(start.RootSourceGenerations))
		for k, v := range start.RootSourceGenerations {
			rootGens[k] = v
		}
	}
	var rootEpochs map[string]tools.WatchEpochSnapshot
	if len(start.RootWatchEpochs) > 0 {
		rootEpochs = make(map[string]tools.WatchEpochSnapshot, len(start.RootWatchEpochs))
		for k, ep := range start.RootWatchEpochs {
			rootEpochs[k] = tools.WatchEpochSnapshot{BootID: ep.BootID, Value: ep.Value}
		}
	}
	return tools.VerificationStartSnapshot{
		ScopeSourceGeneration: start.ScopeSourceGeneration,
		RootSourceGenerations: rootGens,
		RootWatchEpochs:       rootEpochs,
	}
}

func truncateUTF8Head(value string, maxBytes int) string {
	return runeclamp.FitBytes(strings.ToValidUTF8(value, "�"), maxBytes)
}

func truncateUTF8Tail(value string, maxBytes int) string {
	return runeclamp.FitBytesTail(strings.ToValidUTF8(value, "�"), maxBytes)
}
