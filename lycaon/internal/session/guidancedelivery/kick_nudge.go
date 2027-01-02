package guidancedelivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/owedresults"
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

// PendingIDs drops guidance whose live obligation has cleared and
// lists the kicks the turn opening now delivers.
func (m *Service) PendingIDs(ctx context.Context, sessionID string) []string {
	return m.kicks.PendingKickIDsUnless(sessionID, func(id, subject string) bool {
		cleared, err := m.cleared(ctx, sessionID, id, subject)
		if err != nil {
			slog.WarnContext(ctx, "keep guidance after read failure", "session_id", sessionID, "job_id", subject, "error", err)
			return false
		}
		return cleared
	})
}

// A failed observation keeps the notice queued without authorizing delivery.
func (m *Service) cleared(ctx context.Context, sessionID, id, subject string) (bool, error) {
	switch {
	case anchor.SameInform(id, anchor.ReviewLoopContinue), anchor.SameInform(id, anchor.ReviewLoopDecide):
		if m.workflows == nil {
			return false, nil
		}
		pending, err := m.workflows.Policy.ActiveReviewVerdictPending(ctx, sessionID)
		if err != nil {
			return false, err
		}
		return !pending, nil
	case anchor.SameInform(id, anchor.WorkerRoundNotice):
		if m.rounds == nil {
			return false, nil
		}
		running, err := m.rounds.RoundRunning(ctx, subject)
		if err != nil {
			return false, err
		}
		return !running, nil
	case anchor.SameInform(id, anchor.FeedbackPending):
		pending, known := m.pendingInput(ctx, sessionID)
		return known && !pending, nil
	default:
		return false, nil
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

// DeliverPending records, for the turn being opened, every result the session
// is owed but those shows names, then every queued kick, oldest first. A turn
// opened for one fact so also sees the facts that waited before it. What cannot
// be read waits for a later turn; if nothing else was recorded, it is returned
// as owedresults.ErrUnread.
func (m *Service) DeliverPending(ctx context.Context, sessionID string, shows map[owedresults.Kind][]string) error {
	told, unread, err := m.deliverOwed(ctx, sessionID, shows)
	if err != nil {
		return errors.Join(err, unread)
	}
	kicked, unreadKicks, err := m.deliverKicks(ctx, sessionID)
	unread = errors.Join(unread, unreadKicks)
	if err != nil {
		return errors.Join(err, unread)
	}
	if unread == nil {
		return nil
	}
	if !told && !kicked {
		return &noticeerr.UnreadError{Fact: "owed results and notices", Cause: errors.Join(owedresults.ErrUnread, unread)}
	}
	slog.WarnContext(ctx, "a turn opens without results or notices that cannot be read", "session_id", sessionID, "error", unread)
	return nil
}

// deliverKicks records the queued kicks and reports whether there was one.
// unread is why others stay queued.
func (m *Service) deliverKicks(ctx context.Context, sessionID string) (kicked bool, unread, err error) {
	kicks := m.kicks
	type notice struct{ id, subject string }
	unreadable := map[notice]bool{}
	renderCtx, _, ok, err := m.renderContext(ctx, sessionID)
	if err != nil {
		return kicked, nil, fmt.Errorf("build coordinator kick render context: %w", err)
	}
	if !ok {
		return kicked, nil, nil
	}
	for range kick.MaxQueuedGuidance + 1 {
		kickID := kicks.TakePendingKickIDUnless(sessionID, func(id, subject string) kick.KickStanding {
			key := notice{id, subject}
			if unreadable[key] {
				return kick.KickUnread
			}
			cleared, err := m.cleared(ctx, sessionID, id, subject)
			switch {
			case err != nil:
				unreadable[key] = true
				unread = errors.Join(unread, fmt.Errorf("read whether guidance %s %s still applies: %w", id, subject, err))
				return kick.KickUnread
			case cleared:
				return kick.KickCleared
			}
			return kick.KickDue
		})
		if kickID == "" {
			return kicked, unread, nil
		}
		rendered, lease, ok, err := kicks.RenderPendingNudgeParts(ctx, sessionID, renderCtx)
		if err != nil {
			return kicked, unread, fmt.Errorf("render pending coordinator kick: %w", err)
		}
		if !ok {
			continue
		}
		if _, err := m.appendHostKickMessage(ctx, sessionID, kickID, rendered.Text, rendered.Parts...); err != nil {
			return kicked, unread, err
		}
		kicks.AckPendingNudge(sessionID, lease)
		kicked = true
	}
	return kicked, unread, nil
}

func (m *Service) appendHostKickMessage(ctx context.Context, sessionID, kickID, nudge string, parts ...api.MessageContentPart) (api.Message, error) {
	nudge = strings.TrimSpace(nudge)
	if nudge == "" {
		return api.Message{}, nil
	}
	rows := []api.Message{hostKickMessage(uuid.NewString(), strings.TrimSpace(kickID), nudge, parts, time.Now().UTC())}
	if err := m.transcript.Append(ctx, sessionID, rows...); err != nil {
		return api.Message{}, err
	}
	return rows[0], nil
}

func hostKickMessage(id, kickID, text string, parts []api.MessageContentPart, at time.Time) api.Message {
	kind := api.MessageKindHostNudge
	if anchorID, ok := anchor.ParseID(kickID); ok {
		kickID = anchorID.String()
		kind = api.MessageKindHostKick
	} else if kickID != "" {
		kind = api.MessageKindCoordinatorGuidance
	}
	return api.Message{
		ID:           id,
		Role:         api.MessageRoleUser,
		Content:      text,
		ContentParts: parts,
		Origin:       api.MessageOriginHost,
		Authority:    api.ContentAuthoritySystem,
		TrustTier:    api.ContentTrustTierTrusted,
		Kind:         kind,
		HostSignalID: kickID,
		Visibility:   api.MessageVisibilityInternal,
		CreatedAt:    at,
	}
}

// TakePhase renders and records the guidance of a phase entered since
// the coordinator's last model call. Only a coordinator turn waits on a phase.
func (m *Service) TakePhase(ctx context.Context, sessionID string) ([]api.Message, error) {
	kicks := m.kicks
	key := anchor.PhaseEntered.String()
	if !kicks.HasLatest(sessionID, key) {
		return nil, nil
	}
	renderCtx, _, ok, err := m.renderContext(ctx, sessionID)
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
	msg, err := m.appendHostKickMessage(ctx, sessionID, kickID, text)
	if err != nil {
		return nil, err
	}
	kicks.AckLatest(sessionID, key, lease)
	return []api.Message{msg}, nil
}

func (m *Service) renderContext(ctx context.Context, sessionID string) (kick.CoordinatorKickRenderContext, workeroutcomes.ParentReading, bool, error) {
	var rc kick.CoordinatorKickRenderContext
	var parent workeroutcomes.ParentReading
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil) {
		return rc, parent, true, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return rc, parent, true, nil
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			return rc, parent, false, nil
		}
		return kick.CoordinatorKickRenderContext{}, workeroutcomes.ParentReading{}, false, fmt.Errorf("load session: %w", err)
	}
	if sess == nil {
		return rc, parent, false, nil
	}
	if m.state != nil {
		reading := m.state.ForSessionWithReading(ctx, sess)
		state := reading.State
		parent = reading.Parent
		rc.BatchPhase = state.BatchPhase
		rc.BatchSeq = state.BatchSeq
		rc.WorkersInFlight = parent.ActiveRoundsExcluding("")
		rc.PendingOverlays = len(state.PendingOverlayIDs)
		rc.PartialWorkers = len(state.WorkersNeedingCoordinatorNames)
		rc.PartialWorkerNames = state.WorkersNeedingCoordinatorNames
	}
	msgs, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return kick.CoordinatorKickRenderContext{}, workeroutcomes.ParentReading{}, false, fmt.Errorf("load session transcript: %w", err)
	}
	if !sess.IsWorkerChild() {
		paths, err := workeroutcomes.ParentSessionMergedWriteChangedPaths(ctx, m.workers, sess.ProjectID, sess.ID)
		if err == nil && len(paths) > 0 {
			rc.PromotedPaths = paths
		}
	}
	frame := inject.CoordinatorTurnFrame{}
	if m.frame != nil {
		built, err := m.frame.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
		if err != nil {
			if _, notRunnable := runstate.IsNotRunnable(err); notRunnable {
				return rc, parent, false, nil
			}
			return kick.CoordinatorKickRenderContext{}, workeroutcomes.ParentReading{}, false, fmt.Errorf("build coordinator turn frame: %w", err)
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
			return kick.CoordinatorKickRenderContext{}, workeroutcomes.ParentReading{}, false, fmt.Errorf("build kick request reader: %w", err)
		}
		rc.Reader = reader
	}
	obs, err := m.GateObligations(ctx, sessionID, frame, rc.Reader)
	if err != nil {
		return kick.CoordinatorKickRenderContext{}, workeroutcomes.ParentReading{}, false, err
	}
	rc.GateObligations = obs
	rc.ProgressOpenItems, rc.ProgressClosureArmed, err = m.closureState(ctx, sessionID)
	if err != nil {
		return kick.CoordinatorKickRenderContext{}, workeroutcomes.ParentReading{}, false, err
	}
	return rc, parent, true, nil
}

// closureState reports whether the checklist waits for worker results and, if
// so, its open steps.
func (m *Service) closureState(ctx context.Context, sessionID string) (open int, armed bool, err error) {
	if m == nil || m.progress == nil {
		return 0, false, nil
	}
	root, err := sessiontree.RootOf(ctx, m.sessionStore, sessionID)
	if err != nil {
		return 0, false, err
	}
	waiting, err := m.closure.Reconciliation(ctx, root)
	if err != nil || waiting == nil {
		return 0, false, err
	}
	snapshot, err := m.progress.Snapshot(ctx, root)
	if err != nil {
		return 0, false, err
	}
	return snapshot.OpenStepCount(), true, nil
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
	if err != nil {
		return false, err
	}
	if run == nil || run.Status != api.WorkflowRunStatusRunning {
		return false, nil
	}
	sess, err := m.sessionStore.Get(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if sess == nil {
		return false, nil
	}
	frame, err := m.frame.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
	if err != nil {
		return false, err
	}
	return len(unsatisfiedFrameGateLeaves(frame)) > 0, nil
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
		manifest, err := m.workflows.Policy.ActiveManifest(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		fb = fb.WithWorkflowArchive(manifest.Archive)
	}
	runCtx := frame.RunContext
	leaves := unsatisfiedFrameGateLeaves(frame)
	extras := feedback.PlanStubGateExtras(frame.Runtime.BlueprintBody)
	if frame.Runtime.PhaseExit != nil {
		extras = feedback.WithReviewAgents(extras, frame.Runtime.PhaseExit.ReviewAgents)
	}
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
