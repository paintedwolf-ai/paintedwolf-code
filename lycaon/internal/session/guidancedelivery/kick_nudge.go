package guidancedelivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/session/store"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// InstallAnchorRegistry installs configured anchor bindings.
func (m *Service) InstallAnchorRegistry() error {
	if m == nil {
		return nil
	}
	reg, err := anchor.LoadRegistryFromConfigRoot()
	if err != nil {
		return fmt.Errorf("load anchor registry: %w", err)
	}
	anchor.SetDefaultRegistry(reg)
	m.anchors.SetRegistry(reg)
	return nil
}

// Emit queues guidance for the next prompt.
func (m *Service) Emit(ctx context.Context, sessionID string, id anchor.ID, env anchor.Envelope) {
	m.anchors.Emit(ctx, sessionID, id, env)
}

// EmitMatch queues guidance with selector facts.
func (m *Service) EmitMatch(ctx context.Context, sessionID string, id anchor.ID, env anchor.Envelope, match anchor.MatchContext) {
	m.anchors.EmitMatch(ctx, sessionID, id, env, match)
}

// Drop removes queued or staged guidance.
func (m *Service) Drop(sessionID string, id anchor.ID) {
	m.anchors.Drop(sessionID, id)
}

// DropSubject removes queued or staged guidance for one subject.
func (m *Service) DropSubject(sessionID string, id anchor.ID, subject string) bool {
	if m == nil || m.kicks == nil {
		return false
	}
	templateID := anchor.InformRender(id)
	if templateID == "" {
		templateID = id.String()
	}
	return m.kicks.DropKickSubject(sessionID, templateID, subject)
}

// PendingIDs drops guidance whose live obligation has cleared and
// lists the kicks the turn opening now delivers.
func (m *Service) PendingIDs(ctx context.Context, sessionID string) []string {
	return m.kicks.PendingKickIDsUnless(sessionID, m.cleared(ctx, sessionID))
}

// cleared reports guidance whose obligation cleared while it waited.
func (m *Service) cleared(ctx context.Context, sessionID string) kick.KickSkip {
	feedbackPending := anchor.InformRender(anchor.FeedbackPending)
	roundNotice := anchor.InformRender(anchor.WorkerRoundNotice)
	workerFinished := anchor.InformRender(anchor.WorkerTaskFinished)
	return func(id, subject string) bool {
		if anchor.SameInform(id, anchor.ReviewLoopContinue) || anchor.SameInform(id, anchor.ReviewLoopDecide) {
			if m.workflows == nil {
				return false
			}
			pending, err := m.workflows.Policy.ActiveReviewVerdictPending(ctx, sessionID)
			if err != nil {
				slog.WarnContext(ctx, "Read review verdict; its guidance stays queued", "session_id", sessionID, "error", err)
			}
			return err == nil && !pending
		}
		if id == roundNotice {
			return m.rounds != nil && !m.rounds.RoundRunning(subject)
		}
		if id == workerFinished || anchor.SameInform(id, anchor.WorkerTaskFinished) {
			if m.rounds != nil && strings.TrimSpace(subject) != "" {
				owed, _, err := m.rounds.CompletionOwed(ctx, sessionID, subject)
				if err != nil {
					slog.WarnContext(ctx, "preserve worker-finished kick after live completion read failure", "session_id", sessionID, "job_id", subject, "error", err)
					return false
				}
				return !owed
			}
			return false
		}
		if id != feedbackPending {
			return false
		}
		pending, known := m.pendingInput(ctx, sessionID)
		if !known {
			return false
		}
		return !pending
	}
}

func (m *Service) pendingInput(ctx context.Context, sessionID string) (pending bool, known bool) {
	if m == nil || m.workflows == nil {
		return false, false
	}
	vars, err := m.workflows.Policy.ScaffoldVarsForSession(ctx, sessionID)
	if err != nil || vars == nil {
		return false, false
	}
	return scaffoldvars.HasPendingUserInput(vars), true
}

// EmitEager queues first-turn worker guidance.
func (m *Service) EmitEager(ctx context.Context, sessionID string, id anchor.ID, data map[string]string) {
	m.anchors.EmitEager(ctx, sessionID, id, data)
}

// DeliverPending records every kick queued for the turn, oldest first,
// so a turn opened for one fact also sees the facts that waited before it.
func (m *Service) DeliverPending(ctx context.Context, sessionID string) error {
	kicks := m.kicks
	baseCleared := m.cleared(ctx, sessionID)
	workerFinished := anchor.InformRender(anchor.WorkerTaskFinished)
	renderCtx, ok, err := m.renderContext(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("build coordinator kick render context: %w", err)
	}
	if !ok {
		return nil
	}
	seenWorkerActionGroups := map[string]bool{}
	for range kick.MaxQueuedGuidance + 1 {
		var observed workeroutcomes.CompletionObservation
		var observedSubject string
		var observeErr error
		stagingCleared := func(id, subject string) bool {
			if id == workerFinished || anchor.SameInform(id, anchor.WorkerTaskFinished) {
				subj := strings.TrimSpace(subject)
				if m.rounds != nil && subj != "" {
					obs, err := m.rounds.ObserveCompletion(ctx, sessionID, subj)
					if err != nil {
						// Preserve the kick in the queue for retry; do not clear or render invented facts.
						observeErr = err
						return false
					}
					if !obs.Owed {
						return true
					}
					observed = obs
					observedSubject = subj
					return false
				}
				return false
			}
			return baseCleared(id, subject)
		}
		kickID := kicks.TakePendingKickIDUnless(sessionID, stagingCleared)
		if observeErr != nil {
			return fmt.Errorf("observe worker completion for kick staging: %w", observeErr)
		}
		if kickID == "" {
			return nil
		}
		itemRenderCtx := renderCtx
		isWorkerFinished := anchor.SameInform(kickID, anchor.WorkerTaskFinished)
		actionGroup := ""
		workerID := ""
		var notice *api.WorkerResultRef
		if isWorkerFinished {
			subject := strings.TrimSpace(kicks.StagedSubject(sessionID))
			workerID = subject
			var subjectObserved workeroutcomes.CompletionObservation
			if subject != "" && subject == observedSubject {
				subjectObserved = observed
				itemRenderCtx.DecisionPending = observed.Facts.DecisionPending
				itemRenderCtx.ObservedWorker = &kick.WorkerObservation{Attempt: observed.Attempt, Decision: observed.Decision}
				if observed.HasNotice {
					itemRenderCtx.CompletedResult = observed.Notice
					if handle, _ := observed.Notice["result_handle"].(string); handle != "" && observed.Attempt > 0 && !observed.Facts.DecisionPending && !observed.Facts.Presented {
						notice = &api.WorkerResultRef{JobID: subject, ResultID: handle, Attempt: observed.Attempt}
					}
				}
			}
			actionGroup = workerFinishedActionGroup(subjectObserved)
			if actionGroup != "" && seenWorkerActionGroups[actionGroup] {
				itemRenderCtx.SuppressGroupAction = true
			}
		}
		rendered, lease, ok, err := kicks.RenderPendingNudgeParts(ctx, sessionID, itemRenderCtx)
		if err != nil {
			return fmt.Errorf("render pending coordinator kick: %w", err)
		}
		if !ok {
			continue
		}
		msg, err := m.appendHostKickMessage(ctx, sessionID, kickID, workerID, rendered.Text, notice, rendered.Parts...)
		if err != nil {
			return err
		}
		if isWorkerFinished && actionGroup != "" && msg.ID != "" {
			seenWorkerActionGroups[actionGroup] = true
		}
		subject := kicks.AckPendingNudge(sessionID, lease)
		if m.onKickAdmitted != nil && msg.ID != "" {
			m.onKickAdmitted(ctx, sessionID, kickID, subject, msg.ID)
		}
	}
	return nil
}

// workerFinishedActionGroup classifies one worker-finished kick so mixed wakes
// preserve distinct required actions (unresolved decisions, pending overlays,
// and ordinary results) in any order while avoiding duplicate group wrappers.
func workerFinishedActionGroup(observed workeroutcomes.CompletionObservation) string {
	if observed.Facts.DecisionPending {
		// Unresolved decisions are never suppressed by sibling kicks.
		return ""
	}
	if observed.Facts.OverlayPending() {
		if handle, _ := observed.Notice["result_handle"].(string); strings.TrimSpace(handle) != "" {
			return "overlay:" + strings.TrimSpace(handle)
		}
		return "overlay"
	}
	return "ordinary"
}

func (m *Service) appendHostKickMessage(
	ctx context.Context,
	sessionID, kickID, workerID, nudge string, notice *api.WorkerResultRef,
	parts ...api.MessageContentPart,
) (api.Message, error) {
	nudge = strings.TrimSpace(nudge)
	if nudge == "" {
		return api.Message{}, nil
	}
	kickID = strings.TrimSpace(kickID)
	kind := api.MessageKindHostNudge
	if anchorID, ok := anchor.ParseID(kickID); ok {
		kickID = anchorID.String()
		kind = api.MessageKindHostKick
	} else if kickID != "" {
		kind = api.MessageKindCoordinatorGuidance
	}
	workerID = strings.TrimSpace(workerID)
	if notice != nil {
		workerID = strings.TrimSpace(notice.JobID)
	}
	kickMsg := api.Message{
		WorkerID:     workerID,
		ID:           uuid.NewString(),
		Role:         api.MessageRoleUser,
		Content:      nudge,
		ContentParts: parts,
		Origin:       api.MessageOriginHost,
		Authority:    api.ContentAuthoritySystem,
		TrustTier:    api.ContentTrustTierTrusted,
		Kind:         kind,
		HostSignalID: kickID,
		Visibility:   api.MessageVisibilityInternal,
		CreatedAt:    time.Now().UTC(),
	}
	if notice != nil {
		saved, err := m.transcript.AppendWorkerNotice(ctx, sessionID, kickMsg, *notice)
		if err != nil {
			if errors.Is(err, store.ErrWorkerNoticeObsolete) {
				return api.Message{}, nil
			}
			return api.Message{}, err
		}
		return saved, nil
	}
	rows := []api.Message{kickMsg}
	if err := m.transcript.Append(ctx, sessionID, rows...); err != nil {
		return api.Message{}, err
	}
	return rows[0], nil
}

// TakePhase renders and records the guidance of a phase entered since
// the coordinator's last model call. Only a coordinator turn waits on a phase.
func (m *Service) TakePhase(ctx context.Context, sessionID string) ([]api.Message, error) {
	kicks := m.kicks
	key := anchor.PhaseEntered.String()
	if !kicks.HasLatest(sessionID, key) {
		return nil, nil
	}
	renderCtx, ok, err := m.renderContext(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("build phase guidance render context: %w", err)
	}
	if !ok {
		return nil, nil
	}
	kickID, text, lease, ok, err := kicks.RenderLatest(ctx, sessionID, key, renderCtx)
	if err != nil {
		return nil, fmt.Errorf("render phase guidance: %w", err)
	}
	if !ok {
		return nil, nil
	}
	msg, err := m.appendHostKickMessage(ctx, sessionID, kickID, "", text, nil)
	if err != nil {
		return nil, err
	}
	kicks.AckLatest(sessionID, key, lease)
	return []api.Message{msg}, nil
}

func (m *Service) renderContext(ctx context.Context, sessionID string) (kick.CoordinatorKickRenderContext, bool, error) {
	var rc kick.CoordinatorKickRenderContext
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil) {
		return rc, true, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return rc, true, nil
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return rc, false, nil
		}
		return kick.CoordinatorKickRenderContext{}, false, fmt.Errorf("load session: %w", err)
	}
	if sess == nil {
		return rc, false, nil
	}
	if m.state != nil {
		state := m.state.ForSession(ctx, sess)
		rc.BatchPhase = state.BatchPhase
		rc.BatchSeq = state.BatchSeq
		rc.WorkersInFlight = state.WorkersInFlight
		rc.PendingOverlays = len(state.PendingOverlayIDs)
	}
	msgs, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return kick.CoordinatorKickRenderContext{}, false, fmt.Errorf("load session transcript: %w", err)
	}
	if m.state != nil {
		rounds, _, err := m.state.WorkerRounds(ctx, sessionID)
		if err != nil {
			return kick.CoordinatorKickRenderContext{}, false, fmt.Errorf("load worker rounds: %w", err)
		}
		names := workeroutcomes.WorkersNeedingCoordinatorNames(rounds)
		rc.PartialWorkers = len(names)
		rc.PartialWorkerNames = names
	}
	if !sess.IsWorkerChild() {
		paths, err := workeroutcomes.ParentSessionMergedWriteChangedPaths(ctx, m.workers, sess.ProjectID, sess.ID)
		if err != nil {
			return kick.CoordinatorKickRenderContext{}, false, fmt.Errorf("load landed worker changes: %w", err)
		}
		if len(paths) > 0 {
			rc.PromotedPaths = paths
		}
	}
	frame := inject.CoordinatorTurnFrame{}
	if m.frame != nil {
		built, err := m.frame.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
		if err != nil {
			if _, notRunnable := runstate.IsNotRunnable(err); notRunnable {
				return rc, false, nil
			}
			return kick.CoordinatorKickRenderContext{}, false, fmt.Errorf("build coordinator turn frame: %w", err)
		}
		frame = built
		rc.WorkflowID = strings.TrimSpace(frame.RunContext.WorkflowID)
		rc.CurrentPhase = strings.TrimSpace(frame.RunContext.CurrentPhase)
		rc.AdvanceWhenGateMet = frame.RunContext.AdvanceWhenGateMet
		rc.FailedLeaves = append([]string(nil), frame.RunContext.FailedLeaves...)
	}
	if m.requestReader == nil {
		slog.WarnContext(ctx, "kick request reader not configured", "session_id", sessionID)
	} else {
		reader, err := m.requestReader(ctx, sess, msgs)
		if err != nil {
			return kick.CoordinatorKickRenderContext{}, false, fmt.Errorf("build kick request reader: %w", err)
		}
		rc.Reader = reader
	}
	obs, err := m.GateObligations(ctx, sessionID, frame, rc.Reader)
	if err != nil {
		return kick.CoordinatorKickRenderContext{}, false, err
	}
	rc.GateObligations = obs
	rc.ProgressOpenItems, rc.ProgressClosureArmed = m.closureState(ctx, sessionID)
	if m.canResumeWait != nil {
		rc.CanResumeWait = m.canResumeWait(sessionID)
	}
	return rc, true, nil
}

// A disarmed closure latch needs no progress count.
func (m *Service) closureState(ctx context.Context, sessionID string) (open int, armed bool) {
	if m == nil || m.progress == nil {
		return 0, false
	}
	root := sessiontree.RootID(ctx, m.sessionStore, sessionID)
	if _, armed = m.closure.Baseline(root); !armed {
		return 0, false
	}
	snapshot, err := m.progress.Snapshot(ctx, root)
	if err != nil {
		return 0, true
	}
	return snapshot.OpenStepCount(), true
}

// Only the active phase contributes open workflow obligations.
func (m *Service) WorkflowObligationsOpen(ctx context.Context, sessionID string) (bool, error) {
	if m == nil || m.workflows == nil || m.frame == nil {
		return false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, nil
	}
	run, err := m.workflows.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil || run.Status != api.WorkflowRunStatusRunning {
		return false, err
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) || err == nil && sess == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	frame, err := m.frame.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
	if err != nil {
		return false, err
	}
	for _, row := range frame.Runtime.Phases {
		if row.ID == strings.TrimSpace(frame.RunContext.CurrentPhase) {
			return slices.ContainsFunc(row.Gates, inject.WorkflowGateState.Blocks), nil
		}
	}
	return len(frame.RunContext.FailedLeaves) > 0, nil
}

// Persisted failed leaves cover phases without runtime gate rows.
func unsatisfiedFrameGateLeaves(frame inject.CoordinatorTurnFrame) []string {
	leaves := append([]string(nil), frame.RunContext.FailedLeaves...)
	current := strings.TrimSpace(frame.RunContext.CurrentPhase)
	for _, row := range frame.Runtime.Phases {
		if row.ID != current {
			continue
		}
		leaves = inject.UnsatisfiedGateIDs(row.Gates)
		break
	}
	return leaves
}

// GateObligations projects unmet gate obligations for the coordinator turn frame.
func (m *Service) GateObligations(ctx context.Context, sessionID string, frame inject.CoordinatorTurnFrame, reader prompts.Reader) ([]prompts.GateObligation, error) {
	if m == nil || m.gateFeedback == nil {
		return nil, nil
	}
	readerVars, err := prompts.Vars(reader, nil)
	if err != nil {
		return nil, fmt.Errorf("gate obligations reader vars: %w", err)
	}
	fb := m.gateFeedback
	if m.workflows != nil && m.workflows.Policy != nil {
		if manifest, ok := m.workflows.Policy.ActiveManifest(ctx, sessionID); ok {
			fb = fb.WithWorkflowArchive(manifest.Archive)
		}
	}
	runCtx := frame.RunContext
	leaves := unsatisfiedFrameGateLeaves(frame)
	extras := feedback.PlanStubGateExtras(frame.Runtime.BlueprintBody)
	if frame.Runtime.PhaseExit != nil {
		extras = feedback.WithReviewAgents(extras, frame.Runtime.PhaseExit.ReviewAgents)
	}
	extras = feedback.WithRequireThreatModel(extras, frame.Runtime.PhaseRequireThreatModel)
	extras = feedback.WithReaderFacts(extras, readerVars)
	rows := fb.ProjectObligations(ctx, leaves, runCtx.AdvanceWhenGateMet, extras)
	if len(rows) == 0 {
		return nil, nil
	}
	out := make([]prompts.GateObligation, len(rows))
	for i, row := range rows {
		out[i] = prompts.GateObligation(row).Clone()
	}
	return out, nil
}
