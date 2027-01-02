package toolcontext

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

// Workers lists a session's workers, including those that have not started.
type Workers interface {
	Workers(ctx context.Context, actor workerrecords.Actor) ([]workerrecords.Worker, error)
}

// Service binds invocation context to structured session and source facts.
type Service struct {
	sessionStore          Sessions
	transcriptStore       Transcript
	workspace             *sessionscope.Service
	limits                *limits.Service
	profiles              *profiles.Service
	captures              *checkpointcontrol.Capture
	execution             *execution.Lifetime
	projects              Projects
	workers               Workers
	workerCycleIdle       func(context.Context, *api.Session, string) (bool, error)
	loopbackProv          tools.LoopbackEndpointObserver
	SourceLedger          sourceledger.Recorder
	outsideReads          sourceledger.ChatFileRecorder
	history               tools.SourceHistory
	commands              sourceledger.CommandWindowOpener
	gitMutations          tools.SourceGitMutations
	observations          *sourceledger.Inventory
	sourceMutations       sourceeffect.Journal
	checkoutUsage         tools.CheckoutUsageRecorder
	editorDocuments       tools.EditorDocuments
	CredentialFiles       tools.CredentialFiles
	repoProvider          repoinfo.Provider
	recordReaderBinders   []func(context.Context, tools.ToolContext, *recordrelations.Readers)
	rootRecordBinders     []RootRecordReaderBinder
	recordReadersForReach func(tools.ToolContext, *recordrelations.Reach, *recordrelations.Readers)
	dataDir               string
}

func New(sessionStore Sessions, transcriptStore Transcript, workspace *sessionscope.Service, limits *limits.Service, profiles *profiles.Service, captures *checkpointcontrol.Capture, execution *execution.Lifetime) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, workspace: workspace, limits: limits, profiles: profiles, captures: captures, execution: execution}
}
func (m *Service) SetProjects(projects Projects) { m.projects = projects }
func (m *Service) SetWorkers(workers Workers, idle func(context.Context, *api.Session, string) (bool, error)) {
	m.workers, m.workerCycleIdle = workers, idle
}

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
func (m *Service) SetRepoProvider(provider repoinfo.Provider)         { m.repoProvider = provider }

// AddRecordReaderBinder registers an additive binder that attaches record
// relation readers onto the invocation's shared *recordrelations.Readers
// without replacing sibling readers.
func (m *Service) AddRecordReaderBinder(fn func(context.Context, tools.ToolContext, *recordrelations.Readers)) {
	if m == nil || fn == nil {
		return
	}
	m.recordReaderBinders = append(m.recordReaderBinders, fn)
}

// SetRecordReadersForReach installs the binder of the relations whose rows
// depend on the reach of the connection that reads them. It adds them to the readers the
// other binders attached.
func (m *Service) SetRecordReadersForReach(bind func(tools.ToolContext, *recordrelations.Reach, *recordrelations.Readers)) {
	m.recordReadersForReach = bind
}

// RootRecordReaderBinder attaches one root database's readers. rootID and
// incarnation are the project's logical root and roots generation.
type RootRecordReaderBinder func(ctx context.Context, tctx tools.ToolContext, rootID, incarnation string, readers *recordrelations.Readers)

// AddRootRecordReaderBinder registers readers for the relations each root
// database carries.
func (m *Service) AddRootRecordReaderBinder(fn RootRecordReaderBinder) {
	if m == nil || fn == nil {
		return
	}
	m.rootRecordBinders = append(m.rootRecordBinders, fn)
}
