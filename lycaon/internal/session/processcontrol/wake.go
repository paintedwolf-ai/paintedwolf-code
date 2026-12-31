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

// nudgeProcessWait wakes only the owning session's matching process subscription.
func (m *Service) nudgeProcessWait(ctx context.Context, sessionID, handle string, env anchor.Envelope) bool {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	waits, nudges := m.waits, m.nudges
	if waits == nil || nudges == nil {
		return false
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
	published := false
	m.recordOrHold(ctx, completion.SessionID, fact, func(ctx context.Context) error {
		if err := m.recordReport(ctx, completion.SessionID, completion.Attempt, fact, completion.FinishedAt, publishedAt); err != nil {
			return err
		}
		if !published {
			published = true
			observePublishedReport(ctx, completion, fact, publishedAt)
		}
		return m.announceCompletion(ctx, completion.SessionID, fact)
	})
}

// announceCompletion tells the watches and waits on a command that its report
// is stored.
func (m *Service) announceCompletion(ctx context.Context, sessionID string, fact watch.ProcessCompletionFact) error {
	if m.watches != nil {
		if _, err := m.watches.RecordProcessDone(ctx, sessionID, fact); err != nil {
			return err
		}
	}
	m.nudgeProcessWait(ctx, sessionID, fact.Handle, anchor.Envelope{Subject: fact.Handle, CommandCompletionDigest: fact.Report})
	return nil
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

// refusalDelivery ties one offered refusal notice to the exact count rendered
// into the text that reaches the model, advancing the watermark only on ack or
// settled wait delivery.
type refusalDelivery struct {
	bg        *bgprocess.Registry
	sessionID string
	handle    string
	mu        sync.Mutex
	delivered int
}

func (d *refusalDelivery) recordRendered(total int) {
	d.mu.Lock()
	if total > d.delivered {
		d.delivered = total
	}
	d.mu.Unlock()
}

func (d *refusalDelivery) Observe() {
	if d == nil || d.bg == nil {
		return
	}
	d.mu.Lock()
	shown := d.delivered
	d.mu.Unlock()
	if shown > 0 {
		d.bg.Output.ConfirmRefusalsDelivered(d.sessionID, d.handle, shown)
	}
}

func (d *refusalDelivery) Observed() bool {
	if d == nil || d.bg == nil {
		return false
	}
	// Once the job leaves the registry (its completion already reported all
	// refusals) or every refusal has already been delivered, suppress the kick.
	_, total, unshown, ok := d.bg.RefusalObservation(d.sessionID, d.handle)
	return !ok || (total > 0 && unshown <= 0)
}

func (m *Service) refusalEnvelope(notice bgprocess.RefusalNotice) anchor.Envelope {
	delivery := &refusalDelivery{bg: m.Background, sessionID: notice.SessionID, handle: notice.Handle}
	return anchor.Envelope{
		Subject:                strings.TrimSpace(notice.Handle),
		CommandExitObservation: delivery,
		CommandRefusal: func(renderCtx context.Context) string {
			return m.renderCommandRefusal(renderCtx, notice, delivery)
		},
	}
}

// NudgeUnshownProcessRefusal checks once after wait registration whether any
// watched command already has unshown refusals and, if so, ends the wait via
// the same refusal-nudge path as a live refusal notice.
func (m *Service) NudgeUnshownProcessRefusal(ctx context.Context, sessionID string, handles []string, anyProcess bool) {
	if m == nil || m.Background == nil || m.nudges == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	candidates := append([]string(nil), handles...)
	if anyProcess {
		for _, job := range m.Background.ActiveJobs(sessionID) {
			if h := strings.TrimSpace(job.Handle); h != "" && !slices.Contains(candidates, h) {
				candidates = append(candidates, h)
			}
		}
	}
	for _, handle := range candidates {
		_, _, unshown, ok := m.Background.RefusalObservation(sessionID, handle)
		if !ok || unshown <= 0 {
			continue
		}
		notice, ok := m.Background.UnshownRefusalNotice(sessionID, handle)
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

// HandleCommandRefusal reports unshown refusals and wakes a matching process wait.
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

func (m *Service) renderCommandRefusal(ctx context.Context, notice bgprocess.RefusalNotice, delivery *refusalDelivery) string {
	status, known := m.refusalJobStatus(notice.SessionID, notice.Handle)
	var obs confine.Observation
	var unshown int
	if m.Background != nil {
		liveObs, total, remaining, ok := m.Background.RefusalObservation(notice.SessionID, notice.Handle)
		if !ok || (total > 0 && remaining <= 0) {
			return ""
		}
		obs = liveObs
		unshown = remaining
		if delivery != nil && total > 0 {
			delivery.recordRendered(total)
		}
	}
	obs.Running = status.Running
	digest := commandRefusalDigest(notice, obs, unshown, status, known)
	if m.store != nil && m.ToolPolicy != nil {
		if sess, err := m.store.Get(ctx, notice.SessionID); err == nil && sess != nil {
			facts := guidance.ToolResultFacts{Confine: obs}
			if status.Running {
				facts.RunningCommand = notice.Handle
			}
			digest = m.withPostToolGuidance(ctx, sess, notice.OriginTool, digest, facts)
		}
	}
	return digest
}

func (m *Service) refusalJobStatus(sessionID, handle string) (bgprocess.JobStatus, bool) {
	if m == nil || m.Background == nil {
		return bgprocess.JobStatus{}, false
	}
	return m.Background.JobStatus(sessionID, handle)
}

// withPostToolGuidance appends the policy guidance the observation raises for
// the job's own tool.
func (m *Service) withPostToolGuidance(ctx context.Context, sess *api.Session, tool, digest string, facts guidance.ToolResultFacts) string {
	return m.ToolPolicy.AfterToolMessage(ctx, sess, tool, nil, digest, 0, facts)
}

const maxReportedCommandBytes = 1024

func CommandCompletionDigest(completion bgprocess.Completion) string {
	const (
		maxTailBytes    = 4096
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

func commandRefusalDigest(notice bgprocess.RefusalNotice, obs confine.Observation, unshown int, status bgprocess.JobStatus, known bool) string {
	const maxCommandBytes = 1024
	stateField := "state=unknown"
	switch {
	case status.Running:
		stateField = "state=running"
	case known && status.HasExit:
		stateField = fmt.Sprintf("state=finished termination=%s exit_code=%d", status.TerminationReason, status.ExitCode)
	case known:
		stateField = "state=finished"
	}
	digest := fmt.Sprintf("handle=%s tool=%s mode=%s %s elapsed=%s unshown_refusals=%d",
		notice.Handle, notice.OriginTool, notice.Mode, stateField,
		time.Since(notice.StartedAt).Round(time.Millisecond), unshown)
	if len(notice.Stages) > 0 {
		digest += "\ncommand=" + truncateUTF8Head(notice.Stages[0].Command, maxCommandBytes)
	}
	return digest + sandboxRefusalLines(obs)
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
