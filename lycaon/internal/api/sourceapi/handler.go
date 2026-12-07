package sourceapi

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/api/briefingadmin"
	"github.com/lycaon/lycaon/internal/api/editoradmin"
	"github.com/lycaon/lycaon/internal/api/gitadmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/briefinghost"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretspan"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecomparison"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/viewstate"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workscope"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type TranscriptReader interface {
	GetMessage(context.Context, string, string) (wire.Message, error)
	ReadSourceTurn(context.Context, string, int) (messageview.SourceTurn, error)
}
type AttachmentUsage interface {
	PromptAttachmentStorageUsage(context.Context, string) (int64, error)
}

type Deps struct {
	Branches     worker.WorkerBranches
	Git          *gitadmin.Handler
	MutationGate *project.MutationGate
	// CatalogSnapshot and WatchNeedsSeed replace the process source catalog
	// and platform watch policy; nil uses the process defaults.
	CatalogSnapshot CatalogSnapshotFunc
	WatchNeedsSeed  func(rootPath string) bool
	// StartCredentialIndex begins a project's credential-file index.
	StartCredentialIndex func(projectID string)
	EditorClients        *editordoc.ClientLiveness
	ProjectViews         *viewstate.Service
	EditorDocuments      *editordoc.Service
	Events               events.ReplayHub
	Briefings            briefingadmin.Services
	// FileOperations journals file requests.
	FileOperations  *fileops.Service
	ManagedSecrets  *secretcap.Service
	ProjectRegistry project.Registry
	ScanCadence     *scancadence.Service
	SecretSpans     *secretspan.Screener
	SessionStore    *sessionstore.Repositories
	ScratchFolders  *scratch.Folders
	// SourceInventory tracks workspace drift; nil leaves inventory to callers.
	SourceInventory InventoryService
	SourceLedger    *sourceledger.Store
	// SourceMutations applies source writes.
	SourceMutations  *projectsource.SourceMutationService
	VisualStore      visual.Store
	Workers          worker.WorkerQueue
	WorkerWorkspaces *workerworkspace.Service
	AttachmentStore  func(context.Context, string) (blobstore.Store, bool)
	TryRunPromotion  func(context.Context, string)
}

type Handler struct {
	Editor          *editoradmin.Handler
	Analysis        *Analysis
	Briefings       *briefingadmin.Handler
	ComparisonViews *ComparisonViews
	Comparisons     *Comparisons
	History         *History
	Mutations       *Mutations
	Presentation    *Presentation
	Review          *Review
	Trees           *Trees
	Views           *Views
	Watch           *Watch
	Workspace       *Workspace
}

type Analysis struct {
	ProjectRegistry project.Registry
	SessionQueries  requestscope.Sessions
	Workspace       *Workspace
	responses       *httpio.Responder
	sourceIndexes   *projectsource.SourceIndexCache
	warmupPolls     *warmupClock
}

type ComparisonViews struct {
	Comparisons    *Comparisons
	ManagedSecrets *secretcap.Service
	SecretSpans    *secretspan.Screener
	Views          *Views
	Watch          *Watch
	background     *taskgroup.Group
	sourceReaders  *sourcecomparison.Cache
	sourceViews    *sourceViewService
}

type Comparisons struct {
	EditorDocuments   *editordoc.Service
	Git               *gitadmin.Handler
	ManagedSecrets    *secretcap.Service
	ProjectRegistry   project.Registry
	Review            *Review
	SecretSpans       *secretspan.Screener
	SessionQueries    requestscope.Sessions
	TranscriptQueries TranscriptReader
	SourceLedger      *sourceledger.Store
	Views             *Views
	Workspace         *Workspace
	responses         *httpio.Responder
	sourceReaders     *sourcecomparison.Cache
}

type History struct {
	AttachmentStore   func(context.Context, string) (blobstore.Store, bool)
	Comparisons       *Comparisons
	ProjectRegistry   project.Registry
	Review            *Review
	SessionQueries    requestscope.Sessions
	TranscriptQueries TranscriptReader
	AttachmentBlobs   AttachmentUsage
	SourceLedger      *sourceledger.Store
	VisualStore       visual.Store
	Watch             *Watch
	Workers           worker.WorkerQueue
	Workspace         *Workspace
	// Briefings serves stored step briefings beside a Walk page.
	Briefings *briefinghost.Host
	responses *httpio.Responder
}

type Mutations struct {
	Comparisons     *Comparisons
	EditorDocuments *editordoc.Service
	FileOperations  *fileops.Service
	Git             *gitadmin.Handler
	MutationGate    *project.MutationGate
	ProjectRegistry project.Registry
	SessionQueries  requestscope.Sessions
	SourceLedger    *sourceledger.Store
	SourceMutations *projectsource.SourceMutationService
	Workspace       *Workspace
	// SyncWindow replaces the one-second synchronous response window for newly
	// admitted source requests when non-nil; nil uses time.NewTimer(time.Second).
	SyncWindow func(ctx context.Context) <-chan struct{}
	background *taskgroup.Group
	operations Operations
	responses  *httpio.Responder
}

type Presentation struct {
	Views     *Views
	responses *httpio.Responder
}

type Review struct {
	Comparisons     *Comparisons
	Git             *gitadmin.Handler
	ProjectRegistry project.Registry
	SessionQueries  requestscope.Sessions
	SourceLedger    *sourceledger.Store
	// ArrivalAnchorTimeBound caps the ancestry checks behind one lineage page;
	// zero leaves the request context as the only bound.
	ArrivalAnchorTimeBound time.Duration
	responses              *httpio.Responder
}

type Trees struct {
	LocationAccess  func(chat, project, anchor string, exact bool) *wire.SourceLocationAccess
	Presentation    *Presentation
	ProjectRegistry project.Registry
	Review          *Review
	SourceLedger    *sourceledger.Store
	Views           *Views
	Watch           *Watch
	background      *taskgroup.Group
	responses       *httpio.Responder
	sourceViews     *sourceViewService
}

type Views struct {
	ComparisonViews *ComparisonViews
	Comparisons     *Comparisons
	Events          events.ReplayHub
	ProjectRegistry project.Registry
	SessionQueries  requestscope.Sessions
	Trees           *Trees
	Workspace       *Workspace
	background      *taskgroup.Group
	responses       *httpio.Responder
	sourceReaders   *sourcecomparison.Cache
	sourceViews     *sourceViewService
}

type Watch struct {
	CatalogSnapshot      CatalogSnapshotFunc
	EditorDocuments      *editordoc.Service
	Git                  *gitadmin.Handler
	ProjectRegistry      project.Registry
	ScanCadence          *scancadence.Service
	SourceInventory      InventoryService
	WatchNeedsSeed       func(rootPath string) bool
	CoverageForRoot      func(rootPath string) repochange.WatchCoverage
	StartCredentialIndex func(projectID string)
	background           *taskgroup.Group
	responses            *httpio.Responder
	watches              sourcefeed.WatchLifetime
	watchWork            workscope.Group
	watchBindingMu       sync.Mutex
	suspendedWatches     map[string]int
	sourceWatchJobs      map[string]*sourceWatchJob
	watchCoverage        map[string]*projectWatchCoverage
	sourceWatchMu        sync.Mutex
}

type Workspace struct {
	Branches         worker.WorkerBranches
	ManagedSecrets   *secretcap.Service
	MutationGate     *project.MutationGate
	ProjectRegistry  project.Registry
	SecretSpans      *secretspan.Screener
	SessionQueries   requestscope.Sessions
	ScratchFolders   *scratch.Folders
	SourceLedger     *sourceledger.Store
	Watch            *Watch
	Workers          worker.WorkerQueue
	WorkerWorkspaces *workerworkspace.Service
	responses        *httpio.Responder
}

type Operation struct{ ID, Method, Path string }
type Operations struct {
	CopyProjectSource        Operation
	CreateProjectSourceEntry Operation
	DeleteProjectSource      Operation
	RedoProjectSourceHistory Operation
	RenameProjectSource      Operation
	UndoProjectSourceHistory Operation
}

func New(responses *httpio.Responder, background *taskgroup.Group, operations Operations, deps Deps) Handler {
	httpio.RequireDependencies("sourceapi",
		httpio.Required{Name: "EditorDocuments", Present: deps.EditorDocuments != nil},
		httpio.Required{Name: "Briefings.Files", Present: deps.Briefings.Files != nil},
		httpio.Required{Name: "FileOperations", Present: deps.FileOperations != nil},
		httpio.Required{Name: "ManagedSecrets", Present: deps.ManagedSecrets != nil},
		httpio.Required{Name: "MutationGate", Present: deps.MutationGate != nil},
		httpio.Required{Name: "ProjectRegistry", Present: deps.ProjectRegistry != nil},
		httpio.Required{Name: "SessionStore", Present: deps.SessionStore != nil},
		httpio.Required{Name: "SourceLedger", Present: deps.SourceLedger != nil},
		httpio.Required{Name: "SourceMutations", Present: deps.SourceMutations != nil},
		httpio.Required{Name: "Workers", Present: deps.Workers != nil},
		httpio.Required{Name: "Branches", Present: deps.Branches != nil},
	)
	hub := deps.Events
	deps.FileOperations.Observe(func(request fileops.Request) { publishSourceRequest(hub, request) })
	// Editor publications share source path reservations.
	deps.EditorDocuments.SetSourcePaths(deps.SourceMutations.Paths)

	editor := editoradmin.New(responses, background, editoradmin.Dependencies{EditorClients: deps.EditorClients, EditorDocuments: deps.EditorDocuments, ProjectViews: deps.ProjectViews, Events: deps.Events, ManagedSecrets: deps.ManagedSecrets, MutationGate: deps.MutationGate, ProjectRegistry: deps.ProjectRegistry, SecretSpans: deps.SecretSpans, SessionStore: deps.SessionStore.Sessions, SourceLedger: deps.SourceLedger, TryRunPromotion: deps.TryRunPromotion})
	sourceViews := &sourceViewService{}
	sourceReaders := sourcecomparison.NewCache(nil)
	warmupPolls := newWarmupClock()
	h := Handler{Editor: editor}
	h.Analysis = &Analysis{ProjectRegistry: deps.ProjectRegistry, SessionQueries: deps.SessionStore.Sessions, responses: responses, sourceIndexes: projectsource.NewSourceIndexCache(sourcecatalog.Process()), warmupPolls: warmupPolls}
	h.ComparisonViews = &ComparisonViews{ManagedSecrets: deps.ManagedSecrets, SecretSpans: deps.SecretSpans, background: background, sourceReaders: sourceReaders, sourceViews: sourceViews}
	h.Comparisons = &Comparisons{EditorDocuments: deps.EditorDocuments, Git: deps.Git, ManagedSecrets: deps.ManagedSecrets, ProjectRegistry: deps.ProjectRegistry, SecretSpans: deps.SecretSpans, SessionQueries: deps.SessionStore.Sessions, TranscriptQueries: deps.SessionStore.Transcript, SourceLedger: deps.SourceLedger, responses: responses, sourceReaders: sourceReaders}
	h.History = &History{AttachmentStore: deps.AttachmentStore, ProjectRegistry: deps.ProjectRegistry, SessionQueries: deps.SessionStore.Sessions, TranscriptQueries: deps.SessionStore.Transcript, AttachmentBlobs: deps.SessionStore.Attachments, SourceLedger: deps.SourceLedger, VisualStore: deps.VisualStore, Workers: deps.Workers, Briefings: deps.Briefings.Host, responses: responses}
	h.Mutations = &Mutations{EditorDocuments: deps.EditorDocuments, FileOperations: deps.FileOperations, Git: deps.Git, MutationGate: deps.MutationGate, ProjectRegistry: deps.ProjectRegistry, SessionQueries: deps.SessionStore.Sessions, SourceLedger: deps.SourceLedger, SourceMutations: deps.SourceMutations, background: background, operations: operations, responses: responses}
	h.Presentation = &Presentation{responses: responses}
	h.Review = &Review{Git: deps.Git, ProjectRegistry: deps.ProjectRegistry, SessionQueries: deps.SessionStore.Sessions, SourceLedger: deps.SourceLedger, ArrivalAnchorTimeBound: arrivalAnchorTimeBound, responses: responses}
	h.Trees = &Trees{ProjectRegistry: deps.ProjectRegistry, SourceLedger: deps.SourceLedger, background: background, responses: responses, sourceViews: sourceViews}
	h.Views = &Views{Events: deps.Events, ProjectRegistry: deps.ProjectRegistry, SessionQueries: deps.SessionStore.Sessions, background: background, responses: responses, sourceReaders: sourceReaders, sourceViews: sourceViews}
	h.Watch = &Watch{CatalogSnapshot: deps.CatalogSnapshot, EditorDocuments: deps.EditorDocuments, Git: deps.Git, ProjectRegistry: deps.ProjectRegistry, ScanCadence: deps.ScanCadence, SourceInventory: deps.SourceInventory, WatchNeedsSeed: deps.WatchNeedsSeed, StartCredentialIndex: deps.StartCredentialIndex, background: background, responses: responses, sourceWatchJobs: make(map[string]*sourceWatchJob)}
	h.Workspace = &Workspace{Branches: deps.Branches, ManagedSecrets: deps.ManagedSecrets, MutationGate: deps.MutationGate, ProjectRegistry: deps.ProjectRegistry, SecretSpans: deps.SecretSpans, SessionQueries: deps.SessionStore.Sessions, ScratchFolders: deps.ScratchFolders, SourceLedger: deps.SourceLedger, Workers: deps.Workers, WorkerWorkspaces: deps.WorkerWorkspaces, responses: responses}
	h.Analysis.Workspace = h.Workspace
	h.ComparisonViews.Comparisons = h.Comparisons
	h.ComparisonViews.Views = h.Views
	h.ComparisonViews.Watch = h.Watch
	h.Comparisons.Review = h.Review
	h.Comparisons.Views = h.Views
	h.Comparisons.Workspace = h.Workspace
	h.History.Comparisons = h.Comparisons
	h.History.Review = h.Review
	h.History.Watch = h.Watch
	h.History.Workspace = h.Workspace
	h.Mutations.Comparisons = h.Comparisons
	h.Mutations.Workspace = h.Workspace
	h.Presentation.Views = h.Views
	h.Review.Comparisons = h.Comparisons
	h.Trees.Presentation = h.Presentation
	h.Trees.Review = h.Review
	h.Trees.Views = h.Views
	h.Trees.Watch = h.Watch
	h.Views.ComparisonViews = h.ComparisonViews
	h.Views.Comparisons = h.Comparisons
	h.Views.Trees = h.Trees
	h.Views.Workspace = h.Workspace
	h.Workspace.Watch = h.Watch
	h.Editor.OnDocumentOpened = func(ctx context.Context, p *project.Project) {
		h.Watch.ScheduleDegradedWatchRecovery(ctx, p)
	}
	briefingBranchRoot := func(ctx context.Context, projectID, rawWorkerID string) (string, func()) {
		noop := func() {}
		workerID := strings.TrimSpace(rawWorkerID)
		if workerID == "" {
			return "", noop
		}
		task, ok := deps.Workers.Get(workerID)
		if !ok || task == nil || strings.TrimSpace(task.ProjectID) != strings.TrimSpace(projectID) || strings.TrimSpace(task.WorkspaceRoot) == "" {
			return "", noop
		}
		lease, err := worker.LeaseExistingBranch(ctx, task, worker.BranchLeaseOptions{Touch: false})
		if err != nil {
			return "", noop
		}
		return lease.Root, lease.Release
	}
	h.Briefings = briefingadmin.New(responses, briefingadmin.Dependencies{EditorDocuments: deps.EditorDocuments, Briefings: deps.Briefings, ProjectRegistry: deps.ProjectRegistry, SessionStore: deps.SessionStore.Sessions, SourceLedger: deps.SourceLedger, WorkerBranchRoot: briefingBranchRoot})
	return h
}

func (s *Views) SnapshotBytes() int64 { return s.sourceViews.snapshotDisk.Used() }
