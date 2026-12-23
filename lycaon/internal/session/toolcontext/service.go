package toolcontext

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type Sessions interface {
	Get(ctx context.Context, id string) (*api.Session, error)
}

type Transcript interface {
	ReadSourceTurn(ctx context.Context, id string, number int) (messageview.SourceTurn, error)
}
type Projects interface {
	Get(context.Context, string) (*project.Project, error)
}

// Service binds invocation context to structured session and source facts.
type Service struct {
	sessionStore      Sessions
	transcriptStore   Transcript
	workspace         *sessionscope.Service
	limits            *limits.Service
	profiles          *profiles.Service
	captures          *checkpointcontrol.Capture
	execution         *execution.Lifetime
	projects          Projects
	loopbackProv      tools.LoopbackEndpointObserver
	SourceLedger      sourceledger.Recorder
	outsideReads      sourceledger.ChatFileRecorder
	history           tools.SourceHistory
	commands          sourceledger.CommandWindowOpener
	gitMutations      tools.SourceGitMutations
	observations      *sourceledger.Inventory
	sourceMutations   sourceeffect.Journal
	checkoutUsage     tools.CheckoutUsageRecorder
	editorDocuments   tools.EditorDocuments
	CredentialFiles   tools.CredentialFiles
	outputViews       tools.SessionOutputViewRepairer
	scratchExport     *scratchexport.Service
	repoProvider      repoinfo.Provider
	sourceNavDisabled func(ctx context.Context, sessionID string) bool
	withheldPaths     func(ctx context.Context, projectID, projectDir string) tools.PathWithheld
	dataDir           string
}

func New(sessionStore Sessions, transcriptStore Transcript, workspace *sessionscope.Service, limits *limits.Service, profiles *profiles.Service, captures *checkpointcontrol.Capture, execution *execution.Lifetime) *Service {
	return &Service{
		sessionStore:    sessionStore,
		transcriptStore: transcriptStore,
		workspace:       workspace,
		limits:          limits,
		profiles:        profiles,
		captures:        captures,
		execution:       execution,
		scratchExport:   scratchexport.NewService(scratchexport.NewSessionQuota(256<<20), nil),
	}
}
func (m *Service) SetProjects(projects Projects) { m.projects = projects }

// ScratchDir is the session's scratch folder, as tool contexts carry it.
func (m *Service) ScratchDir(ctx context.Context, sess *api.Session) string {
	if m == nil {
		return ""
	}
	return m.execution.PromptScratchDir(ctx, sess)
}
func (m *Service) Project(ctx context.Context, id string) (*project.Project, error) {
	if m == nil || m.projects == nil || strings.TrimSpace(id) == "" {
		return nil, nil
	}
	return m.projects.Get(ctx, id)
}
func (m *Service) SetDataDir(dir string) { m.dataDir = strings.TrimSpace(dir) }
func (m *Service) SetLoopbackObserver(containers tools.LoopbackEndpointObserver) {
	m.loopbackProv = containers
}
func (m *Service) SetSourceLedger(source sourceledger.Recorder, outsideReads sourceledger.ChatFileRecorder, history tools.SourceHistory, commands sourceledger.CommandWindowOpener, mutations tools.SourceGitMutations, observations *sourceledger.Inventory) {
	m.SourceLedger = source
	m.outsideReads = outsideReads
	m.history = history
	m.commands = commands
	m.gitMutations = mutations
	m.observations = observations
}
func (m *Service) SetSourceMutations(source sourceeffect.Journal)     { m.sourceMutations = source }
func (m *Service) SetCheckoutUsage(usage tools.CheckoutUsageRecorder) { m.checkoutUsage = usage }
func (m *Service) SetEditorDocuments(documents tools.EditorDocuments) { m.editorDocuments = documents }
func (m *Service) SetOutputViews(views tools.SessionOutputViewRepairer) {
	if m != nil {
		m.outputViews = views
	}
}
func (m *Service) SetScratchExport(svc *scratchexport.Service) {
	if m != nil {
		m.scratchExport = svc
	}
}
func (m *Service) ScratchExport() *scratchexport.Service {
	if m == nil {
		return nil
	}
	return m.scratchExport
}
func (m *Service) SetRepoProvider(provider repoinfo.Provider) { m.repoProvider = provider }
func (m *Service) SetWithheldPaths(fn func(ctx context.Context, projectID, projectDir string) tools.PathWithheld) {
	if m != nil {
		m.withheldPaths = fn
	}
}
func (m *Service) SetSourceNavDisabled(fn func(ctx context.Context, sessionID string) bool) {
	if m != nil {
		m.sourceNavDisabled = fn
	}
}
