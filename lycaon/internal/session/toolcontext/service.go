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

// SessionRecordReaderBinder binds session-level relations (records.db) onto readers.
type SessionRecordReaderBinder func(ctx context.Context, sess *api.Session, tctx tools.ToolContext, readers *recordrelations.Readers)

// RootRecordReaderBinder binds root-scoped relations (<root>.db) for an
// authenticated logical rootID and incarnation onto readers.
type RootRecordReaderBinder func(ctx context.Context, sess *api.Session, tctx tools.ToolContext, rootID, incarnation string, readers *recordrelations.Readers)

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
	repoProvider      repoinfo.Provider
	recordBinders     []SessionRecordReaderBinder
	rootRecordBinders []RootRecordReaderBinder
	dataDir           string
}

func New(sessionStore Sessions, transcriptStore Transcript, workspace *sessionscope.Service, limits *limits.Service, profiles *profiles.Service, captures *checkpointcontrol.Capture, execution *execution.Lifetime) *Service {
	return &Service{sessionStore: sessionStore, transcriptStore: transcriptStore, workspace: workspace, limits: limits, profiles: profiles, captures: captures, execution: execution}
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
func (m *Service) SetRepoProvider(provider repoinfo.Provider) { m.repoProvider = provider }

// AddRecordReaderBinder registers a session-level record relation provider
// (serving relations in records.db, separate from per-root databases).
func (m *Service) AddRecordReaderBinder(fn SessionRecordReaderBinder) {
	if m == nil || fn == nil {
		return
	}
	m.recordBinders = append(m.recordBinders, fn)
}

// AddRootRecordReaderBinder registers a root-scoped record relation provider
// (one shared composition point for scan, git, source-ledger, and other
// per-root providers).
func (m *Service) AddRootRecordReaderBinder(fn RootRecordReaderBinder) {
	if m == nil || fn == nil {
		return
	}
	m.rootRecordBinders = append(m.rootRecordBinders, fn)
}
