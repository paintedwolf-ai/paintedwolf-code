package policyfacts

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretmint"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/touchedpaths"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Profiles interface {
	PromptToolProfile(context.Context, *api.Session) (string, error)
}
type Service struct {
	profiles                   Profiles
	sessionStore               Sessions
	evidenceStore              Evidence
	workspace                  Workspace
	feedback                   Feedback
	loading                    ActiveTools
	surface                    TurnSurface
	Pipeline                   *oar.GuardPipeline
	MCP                        MCPRuntimeView
	doomLoop                   loopguard.DoomLoopGuard
	mintedCredentials          func() MintedCredentialSource
	rememberSecrets            secretmatch.RememberFunc
	secretFP                   *secretmatch.Fingerprinter
	harvestHas                 HarvestedFingerprint
	ignoredCredentialCandidate func(context.Context, string, string) bool
	credentialSlots            func(context.Context, *api.Session) *secretmint.Inspector
	socketResources            func(ctx context.Context, projectID string, paths []string) []string
	scratchAvailable           func(ctx context.Context, sess *api.Session) bool
	credentialDecisions        credentialDecisions
	authorship                 touchedpaths.AuthoredSource
	candidateReader            candidateReader
	optionalReads              optionalReadNotices
	sourceNav                  *sourcenav.Service
	releasedOutput             ReleasedOutput
}

// observeSocketResources names the host resources whose local service each
// refused socket is.
func (m *Service) observeSocketResources(ctx context.Context, gc *oar.GuardContext, projectID string) {
	if paths := gc.Refusals.RefusedSocketPaths; len(paths) > 0 && m.socketResources != nil {
		gc.Refusals.RefusedSocketHostResources = m.socketResources(ctx, projectID, paths)
	}
}

// SetSocketResources names the host resources whose local service a refused
// socket is.
func (m *Service) SetSocketResources(source func(ctx context.Context, projectID string, paths []string) []string) {
	if m != nil {
		m.socketResources = source
	}
}

// ReleasedOutput counts the files under folders of a session's @output that
// were removed to make room for newer ones.
type ReleasedOutput func(ctx context.Context, sessionID string, folders []string) (int, error)

// SetReleasedOutput installs the count a listing of @output is stated with.
func (m *Service) SetReleasedOutput(count ReleasedOutput) {
	if m != nil {
		m.releasedOutput = count
	}
}

// observeReleasedOutput states what a listed or searched output folder no
// longer holds, once for the whole call.
func (m *Service) observeReleasedOutput(ctx context.Context, gc *oar.GuardContext, sessionID string, folders []string) {
	if len(folders) == 0 || m.releasedOutput == nil {
		return
	}
	removed, err := m.releasedOutput(ctx, sessionID, folders)
	if err != nil {
		slog.WarnContext(ctx, "count removed session output", "session_id", sessionID, "error", err)
		return
	}
	if removed > 0 {
		gc.PutRejectData(policycode.OutputFilesRemoved.String(), map[string]any{"output_files_removed": removed})
	}
}

// SetScratchAvailable reports whether a session has a scratch folder available.
func (m *Service) SetScratchAvailable(fn func(ctx context.Context, sess *api.Session) bool) {
	if m != nil {
		m.scratchAvailable = fn
	}
}

func New(profiles Profiles) *Service {
	return &Service{
		profiles:  profiles,
		sourceNav: sourcenav.NewService(nil, nil, nil),
	}
}
func (m *Service) FillSessionFacts(ctx context.Context, gc *oar.GuardContext, sess *api.Session, tool string, args map[string]any) {
	if gc == nil {
		return
	}
	if sess != nil {
		gc.Session.ProjectID = sess.ProjectID
		gc.Session.SessionID = sess.ID
		gc.Session.SessionPosture = string(sess.Posture)
		gc.Session.SessionMode = string(sess.Mode)
		gc.Session.Principal = sess.OwnerPersonID
		gc.Session.WorkerLeg = sess.IsWorkerChild()
		if !gc.Session.WorkerLeg {
			gc.ObserveCoordinatorSessionRole()
			if gc.Session.Surface == "" && m.surface != nil && sess.ID != "" {
				gc.Session.Surface = m.surface.PromptTurnSurfaceID(sess.ID)
			}
		}
		if m.scratchAvailable != nil {
			gc.Session.ScratchAvailable = m.scratchAvailable(ctx, sess)
		}
		gc.RegisterProvider("paintedwolf.tool_profile", func(gc *oar.GuardContext) error {
			profile, err := m.profiles.PromptToolProfile(ctx, sess)
			if err != nil {
				return err
			}
			gc.Session.PermissionProfile = profile
			return nil
		})
	}
	if caller, ok := people.Caller(ctx); ok {
		gc.Session.Principal = caller.ID
		gc.Session.PrincipalRoles = []string{string(caller.Role)}
	}
	tools.RegisterRecoveryFacts(ctx, gc)
	gc.ObserveToolCall(tool, args)
	gc.DeriveToolClassFacts()
}

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Evidence interface {
	LoadLedger(ctx context.Context, sessionID string) (evidence.Ledger, error)
}
type Workspace interface {
	SettingsPath(context.Context, *api.Session) string
	Roots(context.Context, *api.Session) ([]projectroot.RootRef, error)
}
type Feedback interface {
	RenderResult(context.Context, string, *oar.PipelineResult) (*guidance.Refusal, bool, error)
	DeliverPostToolResult(context.Context, string, string, *oar.PipelineResult) (string, guidance.ToolResultFacts)
}
type ActiveTools interface{ Active(string) map[string]bool }
type TurnSurface interface{ PromptTurnSurfaceID(string) string }
type MCPRuntimeView interface {
	oar.MCPCatalogView
	ToolLoadingModes(context.Context, string) map[string]bool
}

func (m *Service) SetSources(sessionStore Sessions, evidenceStore Evidence, workspace Workspace, feedback Feedback, loading ActiveTools) {
	m.sessionStore, m.evidenceStore = sessionStore, evidenceStore
	m.workspace = workspace
	m.feedback = feedback
	m.loading = loading
}
func (m *Service) SetSurface(surface TurnSurface)                 { m.surface = surface }
func (m *Service) SetPipeline(pipeline *oar.GuardPipeline)        { m.Pipeline = pipeline }
func (m *Service) SetMCPRuntime(runtime MCPRuntimeView)           { m.MCP = runtime }
func (m *Service) SetDoomLoopGuard(guard loopguard.DoomLoopGuard) { m.doomLoop = guard }
