package sourceapi

import (
	"context"
	"encoding/json"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcetree"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type workerWorkspaceProjection struct {
	details        []wire.WorkerWorkspaceDescriptor
	tree           []sourcetree.WorkerWorkspace
	branchRoots    map[string]struct{}
	familySessions map[string]struct{}
}

// workerDescriptorKey is the D28 comparison tuple for chat-switch replacement.
type workerDescriptorKey struct {
	workspaceKey string
	incarnation  string
	state        wire.WorkerWorkspaceState
}

func workerDescriptorsEqual(a, b []wire.WorkerWorkspaceDescriptor) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if (workerDescriptorKey{a[i].WorkspaceKey, a[i].Incarnation, a[i].State}) !=
			(workerDescriptorKey{b[i].WorkspaceKey, b[i].Incarnation, b[i].State}) {
			return false
		}
	}
	return true
}

func workerWorkspaceLabel(d workerworkspace.Descriptor) string {
	if name := strings.TrimSpace(d.WorkerName); name != "" {
		return name
	}
	if agent := strings.TrimSpace(d.AgentType); agent != "" {
		return agent
	}
	if len(d.WorkspaceKey) >= 8 {
		return "worker-" + d.WorkspaceKey[:8]
	}
	return "worker"
}

func toWireWorkerWorkspaceDescriptor(d workerworkspace.Descriptor, marks *workerworkspace.ChangeMarks) wire.WorkerWorkspaceDescriptor {
	roots := make([]wire.WorkerWorkspaceRoot, 0, len(d.Roots))
	for _, r := range d.Roots {
		roots = append(roots, wire.WorkerWorkspaceRoot{
			CapturedRootID: r.CapturedRootID,
			Label:          r.Label,
			IsPrimary:      r.IsPrimary,
			DisplayPrefix:  r.DisplayPrefix,
		})
	}
	dto := wire.WorkerWorkspaceDescriptor{
		WorkspaceKey:   d.WorkspaceKey,
		WorkerRecordID: d.WorkerRecordID,
		BindingJobID:   d.BindingJobID,
		WorkerName:     d.WorkerName,
		AgentType:      d.AgentType,
		Brief:          d.Brief,
		State:          wire.WorkerWorkspaceState(d.State),
		Incarnation:    d.Incarnation,
		Roots:          roots,
	}
	if marks != nil && marks.Ready {
		if marks.Unavailable {
			dto.ChangesUnavailable = true
		} else {
			dto.ChangeSummary = &wire.WorkerWorkspaceChangeSummary{
				Changed:         marks.Summary.Changed,
				Deleted:         marks.Summary.Deleted,
				UnmappedChanges: marks.Summary.UnmappedChanges,
			}
		}
	}
	return dto
}

func (s *Trees) chatWorkerWorkspaces(ctx context.Context, scope pagedview.Scope, chatID string, includeWorkers bool) (workerWorkspaceProjection, error) {
	if !includeWorkers || strings.TrimSpace(chatID) == "" {
		return workerWorkspaceProjection{}, nil
	}
	if s.Views == nil || s.Views.Workspace == nil || s.Views.Workspace.WorkerWorkspaces == nil {
		return workerWorkspaceProjection{}, nil
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return workerWorkspaceProjection{}, rejectedSourceIntent("chat_id must be a UUID.")
	}
	descriptors, err := s.Views.Workspace.WorkerWorkspaces.Descriptors(ctx, people.Person{ID: scope.Person}, scope.Project, chatID)
	if err != nil {
		return workerWorkspaceProjection{}, err
	}
	out := workerWorkspaceProjection{
		branchRoots:    make(map[string]struct{}, len(descriptors)),
		familySessions: map[string]struct{}{chatID: {}},
	}
	for _, d := range descriptors {
		if d.ChildSessionID != "" {
			out.familySessions[d.ChildSessionID] = struct{}{}
		}
		if d.State == workerworkspace.StateGone {
			continue
		}
		if root := strings.TrimSpace(d.BranchRoot); root != "" {
			out.branchRoots[filepath.Clean(root)] = struct{}{}
		}
		out.details = append(out.details, toWireWorkerWorkspaceDescriptor(d, nil))
		out.tree = append(out.tree, sourcetree.WorkerWorkspace{
			WorkspaceKey:   d.WorkspaceKey,
			WorkerRecordID: d.WorkerRecordID,
			BindingJobID:   d.BindingJobID,
			Label:          workerWorkspaceLabel(d),
			State:          d.State,
			Incarnation:    d.Incarnation,
			Roots:          append([]workerworkspace.Root(nil), d.Roots...),
		})
	}
	return out, nil
}

// treeWorkerResolver binds a sourceView to workerworkspace.Service.Resolve(IntentLive).
type treeWorkerResolver struct {
	service *workerworkspace.Service
	view    *sourceView
}

func (r *treeWorkerResolver) ResolveLive(ctx context.Context, workspaceKey, expectedIncarnation string) (*sourcetree.MountedWorkerWorkspace, error) {
	if r == nil || r.service == nil || r.view == nil {
		return nil, &workerworkspace.Fault{Kind: workerworkspace.FaultNotFound, Message: "worker workspace not found"}
	}
	r.view.mu.Lock()
	chatID := r.view.navigation.treeIntent.ChatID
	scope := r.view.scope
	r.view.mu.Unlock()

	resolved, err := r.service.Resolve(ctx, people.Person{ID: scope.Person}, scope.Project, chatID, workspaceKey, expectedIncarnation, workerworkspace.IntentLive)
	if err != nil {
		return nil, err
	}
	svc := r.service
	branchRoot := resolved.Lease.Root
	rootMap := resolved.RootMap
	return &sourcetree.MountedWorkerWorkspace{
		BranchRoot:  branchRoot,
		Incarnation: resolved.Incarnation,
		Roots:       rootMap,
		Release:     resolved.Release,
		Compute: func(cctx context.Context) (*workerworkspace.ChangeMarks, error) {
			return svc.ComputeChangeMarks(cctx, branchRoot, rootMap)
		},
	}, nil
}

// refreshTreeWorkers recomputes the view's worker workspace descriptors from
// the selected chat family and updates the paged tree if anything changed.
// Failures mark the view's worker section unavailable rather than failing silently.
func (s *Trees) refreshTreeWorkers(ctx context.Context, view *sourceView) {
	view.mu.Lock()
	chatID := view.navigation.treeIntent.ChatID
	includeWorkers := view.navigation.treeIntent.IncludeWorkers
	scope := view.scope
	view.mu.Unlock()

	if !includeWorkers || chatID == "" || view.ctx.Err() != nil {
		return
	}
	if s.Views == nil || s.Views.Workspace == nil || s.Views.Workspace.WorkerWorkspaces == nil {
		return
	}
	proj, err := s.chatWorkerWorkspaces(ctx, scope, chatID, true)
	if err != nil {
		s.markTreeWorkersUnavailable(view, chatID)
		return
	}
	view.mu.Lock()
	if view.ctx.Err() != nil || view.navigation.treeIntent.ChatID != chatID {
		view.mu.Unlock()
		return
	}
	tree := view.navigation.tree
	changed, err := tree.ReplaceWorkerWorkspaces(ctx, proj.tree)
	if err != nil {
		view.mu.Unlock()
		s.markTreeWorkersUnavailable(view, chatID)
		return
	}
	clearedUnavailable := view.navigation.workersUnavailable
	view.navigation.workers = proj.details
	view.navigation.workerBranchRoots = proj.branchRoots
	view.navigation.workerFamilySessions = proj.familySessions
	view.navigation.workersUnavailable = false
	if clearedUnavailable {
		view.projectionRevision = uuid.NewString()
	}
	var previous *sourcetree.Filtered
	if changed && view.navigation.treeIntent.Filter != "" {
		previous = view.changeTreeFilter(view.navigation.treeIntent.Filter)
	}
	view.mu.Unlock()

	if previous != nil {
		previous.Close()
	}
	if changed {
		s.retainSourceWork(view, tree.Prepare())
		s.refreshTreeFilter(view)
		view.notifier.Notify(true)
	} else if clearedUnavailable {
		view.notifier.Notify(true)
	}
}

func (s *Trees) markTreeWorkersUnavailable(view *sourceView, chatID string) {
	view.mu.Lock()
	if view.ctx.Err() != nil || view.navigation.treeIntent.ChatID != chatID {
		view.mu.Unlock()
		return
	}
	alreadyUnavailable := view.navigation.workersUnavailable
	view.navigation.workersUnavailable = true
	if !alreadyUnavailable {
		view.projectionRevision = uuid.NewString()
	}
	view.mu.Unlock()
	if !alreadyUnavailable && view.notifier != nil {
		view.notifier.Notify(true)
	}
}

func (view *sourceView) ownsWorkerBranchRoot(branchRoot string) bool {
	trimmed := strings.TrimSpace(branchRoot)
	if trimmed == "" {
		return false
	}
	clean := filepath.Clean(trimmed)
	view.mu.Lock()
	_, ok := view.navigation.workerBranchRoots[clean]
	view.mu.Unlock()
	return ok
}

// watchTreeWorkers subscribes a tree view with include_workers to the D29
// typed refresh triggers: worker-kind source events, worker lifecycle/round
// completion events, and branch incarnation changes. Never polls.
func (s *Trees) watchTreeWorkers(view *sourceView) {
	if view == nil || !view.navigation.treeIntent.IncludeWorkers {
		return
	}

	// 1. Worker-kind source events (tool-mediated writes in worker branches).
	unsubFeed := sourcefeed.SubscribeAll(func(projectID, _ string, notice sourcefeed.Notice) {
		if projectID != view.scope.Project || notice.WorkspaceKind != wire.SourceWorkspaceKindWorker {
			return
		}
		if len(notice.WorkerIDs) == 0 {
			return
		}
		s.background.Go(view.ctx, func(_ context.Context) {
			s.handleWorkerSourceNotice(view, notice)
		})
	})
	context.AfterFunc(view.ctx, unsubFeed)
	context.AfterFunc(s.background.Context(), unsubFeed)

	// 2. Branch incarnation advances scoped to this view's current worker descriptors (V2).
	if s.Views != nil && s.Views.Workspace != nil && s.Views.Workspace.WorkerWorkspaces != nil {
		unsubInc := s.Views.Workspace.WorkerWorkspaces.SubscribeIncarnation(func(branchRoot string) {
			if !view.ownsWorkerBranchRoot(branchRoot) {
				return
			}
			s.background.Go(view.ctx, func(ctx context.Context) {
				s.refreshTreeWorkers(ctx, view)
			})
		})
		context.AfterFunc(view.ctx, unsubInc)
		context.AfterFunc(s.background.Context(), unsubInc)
	}

	// 3. Worker lifecycle & round completion events on the event hub.
	if s.Views != nil && s.Views.Events != nil {
		evCh, unsubHub, err := s.Views.Events.Subscribe(view.ctx, events.Subscription{
			Project: view.scope.Project,
			Viewer:  people.Person{ID: view.scope.Person},
		})
		if err == nil && evCh != nil {
			context.AfterFunc(view.ctx, unsubHub)
			context.AfterFunc(s.background.Context(), unsubHub)
			s.background.Go(view.ctx, func(ctx context.Context) {
				defer unsubHub()
				for {
					select {
					case <-ctx.Done():
						return
					case <-view.ctx.Done():
						return
					case env, ok := <-evCh:
						if !ok {
							return
						}
						if env.Topic != wire.EventTopicWorker {
							continue
						}
						if len(env.Data) == 0 {
							continue
						}
						var ev wire.WorkerEvent
						if err := json.Unmarshal(env.Data, &ev); err != nil {
							continue
						}
						s.handleWorkerLifecycleEvent(ctx, view, ev)
					}
				}
			})
		}
	}
}

func (s *Trees) handleWorkerSourceNotice(view *sourceView, notice sourcefeed.Notice) {
	view.mu.Lock()
	workers := append([]wire.WorkerWorkspaceDescriptor(nil), view.navigation.workers...)
	tree := view.navigation.tree
	view.mu.Unlock()

	if tree == nil || len(workers) == 0 {
		return
	}

	byJob := make(map[string]string, len(workers))
	for _, w := range workers {
		byJob[w.BindingJobID] = w.WorkspaceKey
	}

	// Map changed paths by root to parent directories for targeted refresh.
	dirsByRoot := make(map[string][]string)
	for _, addr := range notice.Changed {
		dir := path.Dir(addr.Path)
		if dir == "" {
			dir = "."
		}
		dirsByRoot[addr.RootID] = append(dirsByRoot[addr.RootID], dir)
	}

	seenKeys := make(map[string]bool)
	for _, jobID := range notice.WorkerIDs {
		wsKey := byJob[jobID]
		if wsKey == "" || seenKeys[wsKey] {
			continue
		}
		seenKeys[wsKey] = true
		if len(dirsByRoot) == 0 {
			tree.RefreshWorkerWorkspace(wsKey, "", nil)
			continue
		}
		for rootID, dirs := range dirsByRoot {
			tree.RefreshWorkerWorkspace(wsKey, rootID, dirs)
		}
	}
}

func (view *sourceView) workerEventInScope(ev wire.WorkerEvent) bool {
	view.mu.Lock()
	defer view.mu.Unlock()
	if !view.navigation.treeIntent.IncludeWorkers {
		return false
	}
	chatID := view.navigation.treeIntent.ChatID
	if chatID == "" {
		return false
	}
	if ev.ParentSessionID != "" {
		if ev.ParentSessionID == chatID {
			return true
		}
		if _, ok := view.navigation.workerFamilySessions[ev.ParentSessionID]; ok {
			return true
		}
	}
	for _, w := range view.navigation.workers {
		if ev.WorkerID != "" && w.BindingJobID == ev.WorkerID {
			return true
		}
		if ev.WorkerRecordID != "" && w.WorkerRecordID == ev.WorkerRecordID {
			return true
		}
	}
	return false
}

func (s *Trees) handleWorkerLifecycleEvent(ctx context.Context, view *sourceView, ev wire.WorkerEvent) {
	if !view.workerEventInScope(ev) {
		return
	}
	// Recompute descriptors first so new workers, state changes, or lane
	// refreshes appear immediately.
	s.refreshTreeWorkers(ctx, view)

	// On round completion (or merge/promotion transition), refresh disclosed
	// bindings so shell writes or other non-emitting writes appear (D29).
	if !isRoundFinishedStatus(ev.Status) && ev.MergeStatus == "" {
		return
	}
	view.mu.Lock()
	workers := append([]wire.WorkerWorkspaceDescriptor(nil), view.navigation.workers...)
	tree := view.navigation.tree
	view.mu.Unlock()

	if tree == nil {
		return
	}

	var wsKey string
	for _, w := range workers {
		if (ev.WorkerID != "" && w.BindingJobID == ev.WorkerID) ||
			(ev.WorkerRecordID != "" && w.WorkerRecordID == ev.WorkerRecordID) {
			wsKey = w.WorkspaceKey
			break
		}
	}
	if wsKey != "" {
		tree.RefreshWorkerWorkspace(wsKey, "", nil)
	}
}

func isRoundFinishedStatus(status wire.WorkerStatus) bool {
	switch status {
	case wire.WorkerStatusComplete, wire.WorkerStatusFailed, wire.WorkerStatusCanceled, wire.WorkerStatusHeld:
		return true
	default:
		return false
	}
}

func wireTreeSections(sections []sourcetree.Section) []wire.SourceTreeSection {
	out := make([]wire.SourceTreeSection, 0, len(sections))
	for _, sec := range sections {
		out = append(out, wire.SourceTreeSection{
			Kind:  wire.SourceTreeSectionKind(sec.Kind),
			Start: sec.Start,
		})
	}
	return out
}
