package workflow

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/events"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/visual"
	workflowblueprints "github.com/lycaon/lycaon/internal/workflow/blueprints"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	workflowlifecycle "github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	workflowpublication "github.com/lycaon/lycaon/internal/workflow/publication"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	runstate "github.com/lycaon/lycaon/internal/workflow/runstate"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
)

// RunManager composes workflow services against the persistence domains.
type RunManager struct {
	Policy          *workflowruntime.SessionPolicy
	Snapshots       *workflowruntime.Snapshots
	Presentation    *workflowpresentation.Runs
	Fanout          *Fanout
	Ambient         *Ambient
	Coverage        *workflowreview.Coverage
	Assignments     *workflowreview.Assignments
	Verdicts        *workflowreview.Verdicts
	Repairs         *ReviewRepairs
	Inventory       *InventoryAccounting
	Children        *Children
	Reports         *Reports
	Blueprints      *workflowblueprints.Service
	Approvals       *Approvals
	Requests        *workflowinputs.Requests
	Feedback        *workflowinputs.Feedback
	Asks            *workflowinputs.Asks
	Slash           *workflowinputs.SlashCommands
	Phases          *workflowphases.Service
	Publication     *workflowpublication.Runs
	Transcript      *workflowpublication.Messages
	Batch           *runstate.Batches
	Starts          *workflowlifecycle.Admission
	Controls        *workflowlifecycle.Commands
	Recovery        *workflowlifecycle.Recovery
	Store           *runstate.Repository
	Vars            *runstate.Variables
	Journal         *runstate.Journal
	TranscriptStore TranscriptReader
	Resolver        workflowcatalog.Resolver
	Obligations     *Obligations
	UnreadWaits     *runstate.UnreadWaits
}

// NewManager creates a workflow run manager.
func NewManager(store *runstate.Repository, sessions *sessionstore.Repositories, manifests *workflowdef.Registry, pub *events.Publisher) *RunManager {
	if manifests == nil {
		manifests = workflowdef.NewRegistry(nil)
	}
	vars := runstate.NewVariables(store.Runs, store.State, sessions.Sessions)
	gates := workflowgates.FailClosedGateEvaluator{}
	manager := &RunManager{
		Store:           store,
		Vars:            vars,
		TranscriptStore: sessions.Transcript,
		Resolver:        workflowcatalog.Resolver{Overlay: manifests, Sessions: sessions.Sessions, Runs: store.Runs},
	}
	manager.Publication = &workflowpublication.Runs{Events: pub, Sessions: sessions.Sessions, Transactions: store.Transactions}
	manager.UnreadWaits = &runstate.UnreadWaits{Publish: manager.publishUnreadWait, PublishUnread: manager.Publication.PublishUnread}
	manager.Transcript = &workflowpublication.Messages{SessionStore: sessions.Sessions, TranscriptStore: sessions.Transcript, Events: pub, Runs: store.Runs}
	manager.Batch = &runstate.Batches{Runs: store.Runs, Vars: vars}

	journal := &runstate.Journal{Commands: store.Commands, Vars: store.Runs, Directories: &manager.Resolver}
	manager.Journal = journal
	cleanup := &workflowlifecycle.Cleanup{Intents: store.Teardowns, Runs: store.Runs, Resolver: &manager.Resolver}
	manager.Controls = &workflowlifecycle.Commands{Runs: store.Runs, Trees: store.Commands, Vars: vars, Journal: journal, Resolver: &manager.Resolver, Cleanup: cleanup}
	manager.Starts = &workflowlifecycle.Admission{Runs: store.Runs, Starts: store.Starts, SessionStore: sessions.Sessions, TurnStore: sessions.Turns, Resolver: &manager.Resolver, Events: pub, Controls: manager.Controls, Cleanup: cleanup}
	manager.Controls.Admission = manager.Starts
	manager.Controls.Publication = manager.Publication
	manager.Starts.Publication = manager.Publication
	manager.Recovery = &workflowlifecycle.Recovery{Runs: store.Runs, SessionStore: sessions.Sessions, TurnStore: sessions.Turns, Resolver: &manager.Resolver, Journal: journal, Cleanup: cleanup}

	manager.Obligations = &Obligations{Runs: store.Runs, Vars: vars, Resolver: &manager.Resolver}
	questions := manager.buildReviewDomains(store)
	entries := &workflowphases.Entries{Obligations: manager.Obligations}
	manager.Phases = &workflowphases.Service{Runs: store.Runs, Vars: vars, Journal: journal, Resolver: &manager.Resolver, Sessions: sessions.Sessions, Gates: gates, Registry: nil, Publication: manager.Publication, Entries: entries}
	if sessions.Sessions != nil {
		manager.Phases.ResolveEffectiveMode = sessions.Sessions.ResolveEffectiveMode
	}
	manager.Obligations.Phases = manager.Phases
	manager.Verdicts.Phases = manager.Phases
	manager.Starts.Phases = manager.Phases
	manager.Controls.Phases = manager.Phases

	scaffold := &workflowinputs.Scaffold{}
	manager.Blueprints = &workflowblueprints.Service{Runs: store.Runs, Bindings: store.Blueprints, Vars: vars, TranscriptStore: sessions.Transcript, Scaffold: scaffold, Starts: manager.Starts, Controls: manager.Controls, Phases: manager.Phases, Publication: manager.Publication, Transcript: manager.Transcript}
	manager.Approvals = &Approvals{Runs: store.Runs, State: store.State, Records: store.Blueprints, Vars: vars, Resolver: &manager.Resolver, Sessions: sessions.Sessions, Phases: manager.Phases}
	manager.Blueprints.Approvals = manager.Approvals
	cards := &workflowinputs.Cards{SessionStore: sessions.Sessions, TranscriptStore: sessions.Transcript, Transcript: manager.Transcript}
	manager.Requests = &workflowinputs.Requests{Runs: store.Runs, SessionStore: sessions.Sessions, TranscriptStore: sessions.Transcript, Resolver: &manager.Resolver, Vars: vars, Phases: manager.Phases, Publication: manager.Publication, Cards: cards, Approvals: manager.Approvals}
	manager.Feedback = &workflowinputs.Feedback{Runs: store.Runs, Resolver: &manager.Resolver, Vars: vars, Phases: manager.Phases, Cards: cards, Requests: manager.Requests, Controls: manager.Controls, Publication: manager.Publication}
	manager.Requests.Feedback = manager.Feedback
	manager.Asks = &workflowinputs.Asks{Runs: store.Runs, SessionStore: sessions.Sessions, TranscriptStore: sessions.Transcript, Vars: vars, Publication: manager.Publication, Cards: cards, Approvals: manager.Approvals, Feedback: manager.Feedback}
	manager.Slash = &workflowinputs.SlashCommands{Runs: store.Runs, Resolver: &manager.Resolver, Starts: manager.Starts, Controls: manager.Controls, Transcript: manager.Transcript}
	manager.Starts.Plans = manager.Blueprints
	manager.Starts.Approvals = manager.Approvals
	manager.Starts.Requests = manager.Requests
	manager.Starts.Feedback = manager.Feedback
	manager.Controls.Plans = manager.Blueprints
	manager.Controls.Scaffold = scaffold
	manager.Controls.Asks = manager.Asks
	manager.Recovery.Requests = manager.Requests
	manager.Recovery.Approvals = manager.Approvals
	manager.Children = &Children{Runs: store.Runs, Starts: store.Starts, Sessions: sessions.Sessions, Resolver: &manager.Resolver, Vars: vars, Journal: journal, Blueprints: manager.Blueprints, Approvals: manager.Approvals, Phases: manager.Phases, Entries: entries, Publication: manager.Publication, Cleanup: cleanup, Requests: manager.Requests}
	journal.Reconcile = manager.Children.ReconcileCommandReplay
	manager.Approvals.Settlement = manager.Children
	manager.Starts.Settlement = manager.Children
	manager.Requests.Settlement = manager.Children
	manager.Reports = &Reports{Runs: store.Runs, TranscriptStore: sessions.Transcript, Resolver: &manager.Resolver, Vars: vars, Controls: manager.Controls, Phases: manager.Phases}
	manager.Ambient = &Ambient{Runs: store.Runs, Sessions: sessions.Sessions, Resolver: &manager.Resolver, Starts: manager.Starts, Controls: manager.Controls}
	explanations := &Explanations{Sessions: sessions.Sessions, Transcript: manager.Transcript, Obligations: manager.Obligations}
	reviewEvidence := &workflowreview.ReviewEvidence{Vars: vars, TranscriptStore: sessions.Transcript}
	entries.Explanations = explanations
	entries.Reviews = reviewEvidence
	manager.Verdicts.Evidence = reviewEvidence
	manager.Requests.Ambient = manager.Ambient
	manager.Controls.Ambient = manager.Ambient
	manager.Fanout = &Fanout{Runs: store.Runs, Vars: vars, Resolver: &manager.Resolver, Journal: journal, TranscriptStore: sessions.Transcript, Phases: manager.Phases, Questions: questions, Assignments: manager.Assignments}
	manager.Phases.Settlement = manager.Children
	manager.Controls.Settlement = manager.Children
	manager.Recovery.Settlement = manager.Children
	manager.Recovery.Reports = manager.Reports
	manager.Phases.Plans = manager.Blueprints
	manager.Phases.Approvals = manager.Approvals
	manager.Phases.Feedback = manager.Feedback
	entries.Blueprints = manager.Blueprints

	manager.Policy = &workflowruntime.SessionPolicy{Runs: store.Runs, Resolver: &manager.Resolver, Sessions: sessions.Sessions, Checks: manager.Phases, Gates: gates, Approvals: manager.Approvals}
	if sessions.Sessions != nil {
		manager.Policy.ResolveEffectiveMode = sessions.Sessions.ResolveEffectiveMode
	}
	manager.Snapshots = &workflowruntime.Snapshots{Sessions: sessions.Sessions, Checks: manager.Phases, Approvals: manager.Approvals, Coverage: manager.Coverage, Verdicts: manager.Verdicts, UnreadWaits: manager.UnreadWaits}
	manager.Presentation = &workflowpresentation.Runs{Reader: store.Runs, Resolver: &manager.Resolver, Asks: manager.Asks, Scaffold: scaffold, Obligations: manager.Obligations, Choices: manager.Phases, Approvals: manager.Approvals, UnreadWaits: manager.UnreadWaits}
	manager.Fanout.Policy = manager.Policy
	manager.Publication.Projector = manager.Presentation
	manager.Reports.Coverage = manager.Coverage
	manager.Reports.Verdicts = manager.Verdicts

	store.Transactions.SetSessionPersistence(sessions.Sessions, sessions.Transcript)

	manager.Policy.Blueprints = manager.Blueprints
	return manager
}

func (m *RunManager) publishUnreadWait(ctx context.Context, ref runstate.RunRef) error {
	run, err := m.Store.Runs.Get(ctx, ref.ID)
	if errors.Is(err, runstate.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return m.Publication.PublishProjection(ctx, run)
}

// SetVisualArtifacts sets the session-tree artifact store.
func (m *RunManager) SetVisualArtifacts(store visual.Store, rootSessionID func(ctx context.Context, sessionID string) string) {
	if m == nil {
		return
	}
	m.Asks.Artifacts = store
	m.Asks.RootSessionID = rootSessionID
}

func (m *RunManager) SetEvidenceProjectDir(resolve func(context.Context, string) (string, error)) {
	m.Verdicts.EvidenceProjectDir = resolve
	m.Resolver.ProjectDirFallback = resolve
}

// SetConditionRegistry sets the manifest gate evaluator.
func (m *RunManager) SetConditionRegistry(reg *conditions.ConditionRegistry) {
	if m == nil {
		return
	}
	m.Phases.Registry = reg
	m.Approvals.Registry = reg
	if reg != nil {
		gates := RegistryGateEvaluator{Registry: reg, Sessions: m.Policy.Sessions}
		m.Phases.Gates = gates
		m.Policy.Gates = gates
	}
}

// ForgetSession releases guards after session deletion stops further runs and questions.
func (m *RunManager) ForgetSession(sessionID string) {
	if m == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if m.Starts != nil {
		m.Starts.ForgetSession(sessionID)
	}
	m.Asks.ForgetSession(sessionID)
}
