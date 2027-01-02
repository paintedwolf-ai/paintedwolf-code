package preparation

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/sourcebrief"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/session/viewcontext"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

type workspaceNoticeDrainer interface {
	DrainTrunkChangedNotice(keys ...string) (*observation.TrunkChangedNotice, string)
}

type WorkerState interface {
	ForSession(context.Context, *api.Session) surface.ImplementSessionState
}
type WorkerWorkspace interface {
	Enrich(context.Context, *api.Session, tools.ToolContext) (tools.ToolContext, error)
}
type Service struct {
	History          *history.Service
	Loading          *loading.Service
	Profiles         *profiles.Service
	SourceBriefs     *sourcebrief.Service
	ViewContexts     *viewcontext.Service
	ToolContext      *toolcontext.Service
	Workspace        WorkerWorkspace
	Workers          WorkerState
	coordinatorFrame inject.CoordinatorTurnFrameSource
}

func New(history *history.Service, loading *loading.Service, profiles *profiles.Service, sourceBriefs *sourcebrief.Service, viewContexts *viewcontext.Service, toolContext *toolcontext.Service, workspace WorkerWorkspace, workers WorkerState) *Service {
	return &Service{History: history, Loading: loading, Profiles: profiles, SourceBriefs: sourceBriefs, ViewContexts: viewContexts, ToolContext: toolContext, Workspace: workspace, Workers: workers}
}
func (m *Service) SetFrame(frame inject.CoordinatorTurnFrameSource) { m.coordinatorFrame = frame }

type Assembly struct {
	History     []api.Message
	ProfileID   string
	Machine     inject.Machine
	ToolCtx     tools.ToolContext
	TrunkNotice *observation.TrunkChangedNotice
	Notices     []string
}

// Build prepares one prompt run; openingMessageID is the user
// message the turn just recorded, or empty for a continuation.
func (m *Service) Build(ctx context.Context, sess *api.Session, id string, in promptinput.Input, openingMessageID string) (Assembly, error) {
	var zero Assembly
	history, err := m.History.Load(ctx, sess)
	if err != nil {
		return zero, err
	}
	if actionoutcome.RequiresWakeRequest(ctx) && !m.Loading.HasRequest(ctx, sess, history) {
		return zero, actionoutcome.ErrNoRequest
	}
	recorded, _ := m.Loading.RecordedStanding(ctx, id)
	m.Loading.Ledger.Restore(id, recorded, history)
	profileID := strings.TrimSpace(in.ToolProfile)
	if profileID == "" {
		profileID, err = m.Profiles.PromptToolProfile(ctx, sess)
		if err != nil {
			return zero, err
		}
	}
	surfaceID := m.Surface(ctx, sess, profileID, m.History.ApplyView(ctx, sess, history))
	// Fitting may omit the message that owns this turn.
	source := history
	history, _, err = m.History.Fit(ctx, sess, source)
	if err != nil {
		return zero, err
	}
	m.SourceBriefs.Record(ctx, sess, openingMessageID)
	// Select turn additions before constructing their tool context.
	decision, err := m.Loading.Begin(ctx, sess, in, source, history, surfaceID, profileID, openingMessageID)
	if err != nil {
		return zero, err
	}
	machine, err := m.Profiles.CompileMachine(ctx, sess, profileID)
	if err != nil {
		return zero, err
	}
	tctx, err := m.ToolContext.Build(ctx, sess, profileID, machine)
	if err != nil {
		return zero, err
	}
	machine.Surface.SessionScratchDir = tctx.Host.SessionScratchDir
	machine.Surface.Fingerprint = machine.Surface.CacheFingerprint()
	tctx.Turn.TurnWritePinRootID = strings.TrimSpace(in.WritePinRootID)
	tctx.Turn.TurnWritePinGlobs = append([]string(nil), in.WritePinGlobs...)
	tctx, err = m.Workspace.Enrich(ctx, sess, tctx)
	if err != nil {
		return zero, err
	}
	// Preload rendering resolves coordinator surface vars from the live
	// surface and the reader that chose the skill; the prompt loop refreshes
	// the reader for each model request.
	tctx.Turn.TurnSurfaceID = surfaceID
	if decision != nil && decision.Reader().Valid() {
		tctx.Turn.Reader = decision.Reader()
	}
	history = m.ViewContexts.Record(ctx, sess, viewcontext.Scope{Roots: tctx.Source.Roots, Outside: tctx.Source.OutsideRoot, ActiveRootID: tctx.Source.ActiveRootID, Branch: tctx.Source.ProjectSourceBranch}, openingMessageID, history)
	m.Loading.Finish(ctx, sess, id, tctx, decision)
	var trunkNotice *observation.TrunkChangedNotice
	var notices []string
	if drainer, ok := m.Workspace.(workspaceNoticeDrainer); ok && sess != nil {
		jobID := strings.TrimSpace(tctx.Identity.WorkerJobID)
		if jobID == "" {
			jobID = workercontext.Job(ctx)
		}
		if notice, formatted := drainer.DrainTrunkChangedNotice(jobID, sess.ID, tctx.Source.WorkerBranchRoot, sess.WorkspacePath); notice != nil {
			trunkNotice = notice
			notices = append(notices, formatted)
			history = append(history, api.Message{
				ID:              "host-trunk-changed",
				RequestAssembly: requestframe.State{Role: requestframe.RequestNotice},
				Role:            api.MessageRoleSystem,
				Origin:          api.MessageOriginHost,
				Visibility:      api.MessageVisibilityInternal,
				Content:         formatted,
			})
		}
	}
	return Assembly{
		History:     history,
		ProfileID:   profileID,
		Machine:     machine,
		ToolCtx:     tctx,
		TrunkNotice: trunkNotice,
		Notices:     notices,
	}, nil
}

func (m *Service) Surface(ctx context.Context, sess *api.Session, profileID string, history []api.Message) string {
	if m == nil || sess == nil || !guard.IsCoordinatorProfile(profileID) {
		return ""
	}
	var runCtx api.CoordinatorRunContext
	if m.coordinatorFrame != nil {
		if frame, err := m.coordinatorFrame.BuildCoordinatorTurnFrame(ctx, sess.ID, sess); err == nil {
			runCtx = frame.RunContext
		}
	}
	implState := m.Workers.ForSession(ctx, sess)
	return surface.ResolveTurnProfile(runCtx, sess, history, implState).SurfaceID
}
