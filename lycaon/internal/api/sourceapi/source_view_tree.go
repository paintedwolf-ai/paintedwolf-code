package sourceapi

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcetree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Trees) newTreeView(scope pagedview.Scope, p *project.Project, request wire.SourceTreeViewCreate, locations chatLocationProjection, workers workerWorkspaceProjection) *sourceView {
	ctx, cancel := context.WithCancel(s.background.Context())
	view := &sourceView{responses: s.responses, scope: scope, clientID: request.ClientID, sessionID: request.SessionID, worktreeIDs: append([]string(nil), request.WorktreeIds...), workspaceID: p.WorkspaceID(),
		ctx: ctx, cancel: cancel, state: wire.SourceViewStatePreparing, commands: pagedview.NewCommands[string](&s.sourceViews.receipts), expires: time.Now().Add(sourceViewLifetime), projectionRevision: uuid.NewString(), navigation: sourceViewNavigation{
			treeIntent: request.Intent, roots: project.ToAPI(p).Roots}, reviewing: sourceViewReviewing{reviewGeneration: uuid.NewString(), reviewPreparing: true, reviewDirty: true}}
	roots := make([]sourcetree.Root, 0, len(p.Roots))
	for _, root := range p.Roots {
		roots = append(roots, sourcetree.Root{Root: sourcecatalog.Root{ID: root.ID, Path: root.Path}, Label: root.Label})
	}
	view.notifier = pagedview.NewNotifier(250*time.Millisecond, func() { s.Views.publishSourceView(view) })
	for _, root := range roots {
		if err := sourcecatalog.Process().Directories.WarmNavigation(ctx, scope.Project, root.Root); err != nil {
			slog.Warn("Source inventory could not start", "root", root.ID, "error", err)
		}
	}
	view.navigation.outside = locations.details
	view.navigation.workers = workers.details
	view.navigation.workerBranchRoots = workers.branchRoots
	view.navigation.workerFamilySessions = workers.familySessions
	view.navigation.workersUnread = workers.unread
	roots = append(roots, locations.roots...)
	view.navigation.tree = sourcetree.New(ctx, scope, roots, sourcecatalog.Process(), func() { s.treeViewChanged(view) })
	if request.Intent.IncludeWorkers && s.Views != nil && s.Views.Workspace != nil && s.Views.Workspace.WorkerWorkspaces != nil {
		view.navigation.tree.SetWorkerWorkspaceResolver(treeWorkerResolver{service: s.Views.Workspace.WorkerWorkspaces})
	}
	if len(workers.tree) > 0 {
		_, _ = view.navigation.tree.ReplaceWorkerWorkspaces(ctx, request.Intent.ChatID, workers.tree)
	}
	s.watchTreeView(view, p)
	s.watchTreeWorkers(view)
	return view
}

func (s *Trees) prepareTreeView(view *sourceView, release func()) {
	s.background.Go(view.ctx, func(ctx context.Context) {
		defer release()
		view.intentMu.Lock()
		if err := view.navigation.tree.Disclose(ctx, nil, treeDisclosures(view.navigation.treeIntent.Disclosures)...); err != nil {
			view.intentMu.Unlock()
			view.fail(err)
			view.notifier.Notify(true)
			return
		}
		view.navigation.treeInitialized = true
		refreshChat := view.navigation.chatRefreshDue
		view.navigation.chatRefreshDue = false
		done := view.navigation.tree.Prepare()
		view.intentMu.Unlock()
		if refreshChat {
			s.refreshTreeChat(ctx, view)
		}
		select {
		case <-done:
		case <-view.ctx.Done():
			return
		}
		view.mu.Lock()
		view.navigation.treePrepared = true
		view.mu.Unlock()
		s.refreshTreeReview(view)
		view.notifier.Notify(true)
	})
}

func (s *Trees) retainSourceWork(view *sourceView, done <-chan struct{}) {
	_, release, err := s.Views.sourceViewRegistry().registry.Acquire(view.scope, view.id)
	if err != nil {
		return
	}
	s.background.Go(view.ctx, func(_ context.Context) {
		defer release()
		select {
		case <-done:
		case <-view.ctx.Done():
			return
		}
		view.notifier.Notify(true)
	})
}

func (s *Trees) treeViewChanged(view *sourceView) {
	view.notifier.Notify(false)
}

func treeDisclosures(disclosures []wire.SourceTreeDisclosure) []sourcetree.IntentEntry {
	changes := make([]sourcetree.IntentEntry, len(disclosures))
	for i, disclosure := range disclosures {
		changes[i] = sourcetree.IntentEntry{Address: treeAddress(disclosure.Address),
			Disclosure: sourcetree.Disclosure{Open: disclosure.Open, Recursive: disclosure.Recursive}}
	}
	return changes
}
