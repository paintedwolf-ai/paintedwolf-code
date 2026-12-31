package processcontrol

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// nudgeProcessWait wakes only the owning session's matching process subscription.
func (m *Service) nudgeProcessWait(ctx context.Context, sessionID, handle string, wake anchor.ID, env anchor.Envelope) bool {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	waits, nudges := m.waits, m.nudges
	if waits == nil || nudges == nil {
		return false
	}
	if wake == anchor.ProcessRefused {
		if !waits.SessionSleepingOnRefusal(sessionID, handle) {
			return false
		}
		nudges.NudgeProcessRefused(ctx, sessionID, handle, env)
		return true
	}
	if !waits.SessionSleepingOnProcess(sessionID, handle) {
		return false
	}
	nudges.NudgeProcessFinished(ctx, sessionID, handle, env)
	return true
}

// HandleCommandCompletion records a settled command or verify and wakes a matching wait.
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
	if waits, ok := m.waits.(interface {
		WaitReportPending(context.Context, string, string)
	}); ok {
		waits.WaitReportPending(ctx, completion.SessionID, completion.Handle)
	}
	sess, err := m.store.Get(ctx, completion.SessionID)
	if err == nil && sess != nil && len(completion.Stages) > 0 &&
		(completion.OriginTool == verification.ProducerVerify || completion.OriginTool == verification.ProducerCommand) {
		programID := ""
		if completion.ProgramReceipt != nil {
			programID = completion.ProgramReceipt.ProgramID
		}
		m.Verification.RecordSourceRunTerminal(ctx, sess, completion.RunID, completion.OriginTool, tools.SourceRunCapture{
			CheckID: completion.ToolCallID, ProgramID: programID, IsCheck: completion.IsCheck,
			Command: hostcmd.CommandLine(completion.Stages), ExitCode: completion.ExitCode,
			Verdict: verification.BackgroundOutcome(completion), Cwd: completion.Cwd,
			SourceRevision: completion.SourceRevision, SourceRootDigest: completion.SourceRootDigest,
			UserIntentID: completion.UserIntentID, WorkflowRunID: completion.WorkflowRunID,
			VerificationStart: toolsVerificationStart(completion.VerificationStart),
		}, completion.FinishedAt)
	}
	digest := CommandCompletionDigest(completion)
	if sess != nil {
		digest = m.withPostToolGuidance(ctx, sess, completion.OriginTool, digest, guidance.ToolResultFacts{
			Confine: completion.Observation, IndexWatch: completion.IndexWatch,
		})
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
	outcome := awaitstore.OutcomeSatisfied
	if completion.ExitCode != 0 || completion.Failure != nil || completion.BoundaryRefusal != "" {
		outcome = awaitstore.OutcomeFailed
	}
	fact := watch.ProcessCompletionFact{
		OccurrenceID: occID,
		Handle:       handle,
		Outcome:      outcome,
		Code:         completion.ProgramStop.Code,
		Report:       digest,
	}
	unread := err != nil && !errors.Is(err, store.ErrSessionNotFound)
	published := false
	m.recordOrHold(ctx, completion.SessionID, fact, func(ctx context.Context) error {
		if unread {
			var err error
			if sess, err = m.store.Get(ctx, completion.SessionID); err != nil {
				return err
			}
		}
		observed, err := m.recordReport(ctx, completion.SessionID, fact, completion.FinishedAt, publishedAt, completion.ExitObservation.Observed())
		if err != nil {
			return err
		}
		if !published {
			published = true
			observePublishedReport(ctx, completion, fact, publishedAt)
		}
		return m.announceCompletion(ctx, completion, fact, observed, sess != nil && sess.IsWorkerChild())
	})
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

// announceCompletion tells the waits, watches or the session itself that a
// command's report is stored. One of them tells it, so who does is settled
// before anything is said; an error leaves that open.
func (m *Service) announceCompletion(ctx context.Context, completion bgprocess.Completion, fact watch.ProcessCompletionFact, observed, isWorker bool) error {
	handle, occID := fact.Handle, fact.OccurrenceID
	env := anchor.Envelope{
		Subject:                 handle,
		CommandCompletionDigest: fact.Report,
	}
	if completion.ExitObservation != nil {
		env.CommandExitObservation = completion.ExitObservation
	}

	if m.waits != nil && m.nudges != nil && m.waits.SessionSleepingOnProcess(completion.SessionID, completion.Handle) {
		if err := m.claimDirectProcessWait(ctx, completion.SessionID, occID, handle); err != nil {
			return err
		}
		_, watchErr := m.watches.RecordProcessCompletion(ctx, completion.SessionID, fact)
		if m.nudgeProcessWait(ctx, completion.SessionID, completion.Handle, anchor.ProcessFinished, env) || watchErr != nil {
			return watchErr
		}
	}

	if m.watches != nil {
		pres, err := m.watches.RecordProcessCompletion(ctx, completion.SessionID, fact)
		if pres.TransferredKick {
			m.dropQueuedProcessKick(completion.SessionID, handle)
		}
		if err != nil {
			return err
		}
		if pres.Claimed {
			completion.ExitObservation.Observe()
			m.observe(ctx, completion.SessionID, handle)
			return nil
		}
	}

	// A stop reports the exit, not refusals the job met before it.
	stoppedQuietly := completion.TerminationReason == bgprocess.TerminationStoppedByAgent && completion.UnshownRefusals == 0
	if stoppedQuietly || observed || completion.ExitObservation.Observed() {
		return nil
	}
	if !isWorker {
		if m.watches != nil {
			dec, err := watch.ClaimPresentation(ctx, m.watches, watch.SessionOwner(completion.SessionID), occID, watch.ClaimFallbackKick, false, "")
			if err != nil {
				return err
			}
			if !dec.Granted {
				return nil
			}
		}
		m.Guidance.Emit(ctx, completion.SessionID, anchor.ProcessFinished, env)
	}
	return nil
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

func (m *Service) claimDirectProcessWait(ctx context.Context, sessionID, occID, handle string) error {
	if m.watches == nil {
		return nil
	}
	dec, err := watch.ClaimPresentation(ctx, m.watches, watch.SessionOwner(sessionID), occID, watch.ClaimDirectWait, true, "direct_wait:"+handle)
	if dec.TransferredKick {
		m.dropQueuedProcessKick(sessionID, handle)
	}
	return err
}

func (m *Service) dropQueuedProcessKick(sessionID, handle string) {
	if dropper, ok := m.Guidance.(SubjectDropper); ok {
		dropper.DropSubject(sessionID, anchor.ProcessFinished, handle)
	}
}

// HandleCommandRefusal reports unshown refusals and wakes a matching process wait.
func (m *Service) HandleCommandRefusal(ctx context.Context, notice bgprocess.RefusalNotice) {
	if m == nil || strings.TrimSpace(notice.SessionID) == "" {
		return
	}
	sess, err := m.store.Get(ctx, notice.SessionID)
	if err != nil || sess == nil {
		return
	}
	digest := m.withPostToolGuidance(ctx, sess, notice.OriginTool, commandRefusalDigest(notice),
		guidance.ToolResultFacts{Confine: notice.Observation, RunningCommand: notice.Handle})
	env := anchor.Envelope{
		Subject:              strings.TrimSpace(notice.Handle),
		CommandRefusalDigest: digest,
	}
	if m.nudgeProcessWait(ctx, notice.SessionID, notice.Handle, anchor.ProcessRefused, env) {
		return
	}
	if !sess.IsWorkerChild() {
		m.Guidance.Emit(ctx, notice.SessionID, anchor.ProcessRefused, env)
	}
}

// withPostToolGuidance appends the policy guidance the observation raises for
// the job's own tool.
func (m *Service) withPostToolGuidance(ctx context.Context, sess *api.Session, tool, digest string, facts guidance.ToolResultFacts) string {
	return m.ToolPolicy.AfterToolMessage(ctx, sess, tool, nil, digest, 0, facts)
}

func CommandCompletionDigest(completion bgprocess.Completion) string {
	const (
		maxTailBytes    = 4096
		maxCommandBytes = 1024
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
	if stop := completion.ProgramStop; stop.Code != "" {
		digest += "\nprogram_stop_code=" + stop.Code
		if stop.Feedback != "" {
			digest += "\n" + truncateUTF8Head(stop.Feedback, maxTailBytes)
		}
	}
	// Rendered feedback already names them.
	if rest := completion.ProgramStop.Unstarted; rest.Count > 0 && completion.ProgramStop.Feedback == "" {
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

func commandRefusalDigest(notice bgprocess.RefusalNotice) string {
	const maxCommandBytes = 1024
	digest := fmt.Sprintf("handle=%s tool=%s mode=%s state=running elapsed=%s unshown_refusals=%d",
		notice.Handle, notice.OriginTool, notice.Mode,
		time.Since(notice.StartedAt).Round(time.Millisecond), notice.Unshown)
	if len(notice.Stages) > 0 {
		digest += "\ncommand=" + truncateUTF8Head(notice.Stages[0].Command, maxCommandBytes)
	}
	return digest + sandboxRefusalLines(notice.Observation)
}

// sandboxRefusalLines includes recovery options and reporting gaps.
func sandboxRefusalLines(obs confine.Observation) string {
	refusals := obs.Refusals
	if len(refusals.Refusals) == 0 && refusals.Witness == confine.WitnessKernel {
		return ""
	}
	var b strings.Builder
	if len(refusals.Refusals) > 0 {
		b.WriteString("\nsandbox_refusals:")
		for _, r := range refusals.Refusals {
			fmt.Fprintf(&b, "\n- %s count=%d recovery=%s", r.Display(), r.Count, r.Recovery)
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
