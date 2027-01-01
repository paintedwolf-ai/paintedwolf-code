package sourceapi

import (
	"context"
	"encoding/json"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/workersource"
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
	// scratch names the worker row for each worker session's scratch.
	scratch map[string]string
	// unread means the workers could not be read right now.
	unread bool
}

func (n sourceReadNavigation) workersUnavailable() bool { return n.workersUnread && len(n.workers) == 0 }

// showing leaves out workers that have neither a copy of the project nor a
// folder among the chat's locations.
func (w workerWorkspaceProjection) showing(locations []wire.SourceChatLocation) workerWorkspaceProjection {
	empty := func(key string, state workerworkspace.State) bool {
		return state == workerworkspace.StateNone &&
			!slices.ContainsFunc(locations, func(location wire.SourceChatLocation) bool { return location.WorkspaceKey == key })
	}
	w.details = slices.DeleteFunc(slices.Clone(w.details), func(d wire.WorkerWorkspaceDescriptor) bool {
		return empty(d.WorkspaceKey, workerworkspace.State(d.State))
	})
	w.tree = slices.DeleteFunc(slices.Clone(w.tree), func(ws sourcetree.WorkerWorkspace) bool { return empty(ws.WorkspaceKey, ws.State) })
	return w
}

func workerDescriptorsEqual(a, b []wire.WorkerWorkspaceDescriptor) bool {
	return slices.EqualFunc(a, b, func(x, y wire.WorkerWorkspaceDescriptor) bool {
		return x.WorkspaceKey == y.WorkspaceKey && x.Preparation == y.Preparation &&
			x.BindingJobID == y.BindingJobID && x.Incarnation == y.Incarnation && x.State == y.State
	})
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
	descriptors, err := s.Views.Workspace.WorkerWorkspaces.Workers(ctx, people.Person{ID: scope.Person}, scope.Project, chatID)
	if err != nil {
		return workerWorkspaceProjection{unread: true}, ctx.Err()
	}
	out := workerWorkspaceProjection{
		branchRoots:    make(map[string]struct{}, len(descriptors)),
		familySessions: map[string]struct{}{chatID: {}},
		scratch:        make(map[string]string, len(descriptors)),
	}
	for _, d := range descriptors {
		if d.ChildSessionID != "" {
			out.familySessions[d.ChildSessionID] = struct{}{}
			out.scratch[d.ChildSessionID] = d.WorkspaceKey
		}
		if d.State == workerworkspace.StateGone {
			d = d.WithoutCopy()
		}
		if root := strings.TrimSpace(d.BranchRoot); root != "" {
			out.branchRoots[filepath.Clean(root)] = struct{}{}
		}
		out.details = append(out.details, workersource.Descriptor(d, nil))
		out.tree = append(out.tree, sourcetree.WorkerWorkspace{
			WorkspaceKey:   d.WorkspaceKey,
			WorkerRecordID: d.WorkerRecordID,
			BindingJobID:   d.BindingJobID,
			Label:          d.Label(),
			State:          d.State,
			Incarnation:    d.Incarnation,
			Roots:          append([]workerworkspace.Root(nil), d.Roots...),
		})
	}
	return out, nil
}

// treeWorkerResolver leases worker workspaces for a tree without renewing or rebuilding them.
type treeWorkerResolver struct {
	service *workerworkspace.Service
}

func (r treeWorkerResolver) ResolveLive(ctx context.Context, scope pagedview.Scope, chatID string, workspace sourcetree.WorkerWorkspace) (*sourcetree.MountedWorkerWorkspace, error) {
	resolved, err := r.service.Resolve(ctx, people.Person{ID: scope.Person}, scope.Project, chatID, workspace.WorkspaceKey, workspace.Incarnation)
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
// Workers that cannot be read right now stay as they were and are read again later.
func (s *Trees) refreshTreeWorkers(ctx context.Context, view *sourceView) {
	view.mu.Lock()
	chatID := view.navigation.treeIntent.ChatID
	includeWorkers := view.navigation.treeIntent.IncludeWorkers
	scope := view.scope
	unread := view.navigation.workersUnread
	view.mu.Unlock()

	if !includeWorkers || chatID == "" || view.ctx.Err() != nil {
		return
	}
	if s.Views == nil || s.Views.Workspace == nil || s.Views.Workspace.WorkerWorkspaces == nil {
		return
	}
	if unread {
		// The chat's places were left as they were while its workers could not be read.
		s.refreshTreeChat(ctx, view)
		return
	}
	proj, err := s.chatWorkerWorkspaces(ctx, scope, chatID, true)
	if err != nil {
		return
	}
	if proj.unread {
		s.markTreeWorkersUnread(view, chatID)
		return
	}
	view.mu.Lock()
	if view.ctx.Err() != nil || view.navigation.treeIntent.ChatID != chatID {
		view.mu.Unlock()
		return
	}
	tree := view.navigation.tree
	proj = proj.showing(view.navigation.outside)
	changed, err := tree.ReplaceWorkerWorkspaces(ctx, chatID, proj.tree)
	if err != nil {
		view.mu.Unlock()
		s.markTreeWorkersUnread(view, chatID)
		return
	}
	detailsChanged := view.navigation.workersUnread || !workerDescriptorsEqual(view.navigation.workers, proj.details)
	view.navigation.workers = proj.details
	view.navigation.workerBranchRoots = proj.branchRoots
	view.navigation.workerFamilySessions = proj.familySessions
	view.navigation.workersUnread = false
	if detailsChanged {
		view.projectionRevision = uuid.NewString()
	}
	view.mu.Unlock()

	if changed {
		s.retainSourceWork(view, tree.Prepare())
		view.notifier.Notify(true)
	} else if detailsChanged {
		view.notifier.Notify(true)
	}
}

func (s *Trees) markTreeWorkersUnread(view *sourceView, chatID string) {
	view.mu.Lock()
	if view.ctx.Err() != nil || view.navigation.treeIntent.ChatID != chatID {
		view.mu.Unlock()
		return
	}
	shown := view.markWorkersUnreadLocked()
	view.mu.Unlock()
	if shown && view.notifier != nil {
		view.notifier.Notify(true)
	}
}

// markWorkersUnreadLocked reports whether the view shows the difference.
func (view *sourceView) markWorkersUnreadLocked() bool {
	shown := !view.navigation.workersUnread && len(view.navigation.workers) == 0
	view.navigation.workersUnread = true
	if shown {
		view.projectionRevision = uuid.NewString()
	}
	return shown
}

// rereadUnread asks again for what the tree could not read before.
func (s *Trees) rereadUnread(view *sourceView) {
	tree := view.navigation.tree
	if tree == nil {
		return
	}
	tree.RereadUnread()
	view.mu.Lock()
	workers := view.navigation.workersUnread
	view.mu.Unlock()
	if workers {
		s.background.Go(view.ctx, func(ctx context.Context) { s.refreshTreeChat(ctx, view) })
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

// watchTreeWorkers subscribes a tree view with include_workers to typed
// refresh triggers: worker-kind source events, worker lifecycle/round
// completion events, and branch incarnation changes. Never polls.
func (s *Trees) watchTreeWorkers(view *sourceView) {
	if view == nil || !view.navigation.treeIntent.IncludeWorkers {
		return
	}

	// 1. Worker-kind source events (tool-mediated writes in worker branches).
	unsubFeed := sourcefeed.SubscribeAll(func(projectID, workspaceID string, notice sourcefeed.Notice) {
		if projectID != view.scope.Project || notice.WorkspaceKind != wire.SourceWorkspaceKindWorker {
			return
		}
		if workspaceID == "" && len(notice.WorkerIDs) == 0 {
			return
		}
		s.background.Go(view.ctx, func(_ context.Context) {
			s.handleWorkerSourceNotice(view, workspaceID, notice)
		})
	})
	context.AfterFunc(view.ctx, unsubFeed)
	context.AfterFunc(s.background.Context(), unsubFeed)

	// 2. Branch incarnation advances scoped to this view's current worker descriptors.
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

func (s *Trees) handleWorkerSourceNotice(view *sourceView, workspaceID string, notice sourcefeed.Notice) {
	view.mu.Lock()
	workers := append([]wire.WorkerWorkspaceDescriptor(nil), view.navigation.workers...)
	tree := view.navigation.tree
	view.mu.Unlock()

	if tree == nil || len(workers) == 0 {
		return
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

	for _, wsKey := range noticeWorkspaces(workers, workspaceID, notice.WorkerIDs) {
		if len(dirsByRoot) == 0 {
			tree.RefreshWorkerWorkspace(wsKey, "", nil)
			continue
		}
		for rootID, dirs := range dirsByRoot {
			tree.RefreshWorkerWorkspace(wsKey, rootID, dirs)
		}
	}
}

// A workspace key names the folder directly. Some writers supply a
// project workspace instead, in which case only actual job bindings match.
func noticeWorkspaces(workers []wire.WorkerWorkspaceDescriptor, workspaceID string, jobIDs []string) []string {
	var keys []string
	for _, w := range workers {
		if workspaceID != "" && w.WorkspaceKey == workspaceID {
			return []string{workspaceID}
		}
		if w.BindingJobID != "" && slices.Contains(jobIDs, w.BindingJobID) {
			keys = append(keys, w.WorkspaceKey)
		}
	}
	return keys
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
	// bindings so shell writes or other non-emitting writes appear.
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
	case wire.WorkerStatusPending, wire.WorkerStatusRunning, wire.WorkerStatusWaiting:
		return false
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
