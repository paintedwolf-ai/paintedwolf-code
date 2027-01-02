package sourceapi

import (
	"context"
	"reflect"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (view *sourceView) outsideLocations() []wire.SourceChatLocation {
	view.mu.Lock()
	defer view.mu.Unlock()
	return view.navigation.outside
}

// readTreeChat reads what a chat adds to the tree: its places outside the
// project and its workers, each with its own scratch. Workers that cannot be
// read right now are marked unread rather than failing the chat.
func (s *Trees) readTreeChat(ctx context.Context, scope pagedview.Scope, p *project.Project, chatID string, includeWorkers bool) (chatLocationProjection, workerWorkspaceProjection, error) {
	workers, err := s.chatWorkerWorkspaces(ctx, scope, chatID, includeWorkers)
	if err != nil {
		return chatLocationProjection{}, workerWorkspaceProjection{}, err
	}
	locations, err := s.chatLocations(ctx, scope, p, chatID, workers.scratch)
	if err != nil {
		return chatLocationProjection{}, workerWorkspaceProjection{}, err
	}
	return locations, workers.showing(locations.details), nil
}

// readViewChat reads what chatID adds to an open tree.
func (s *Trees) readViewChat(ctx context.Context, view *sourceView, chatID string) (chatLocationProjection, workerWorkspaceProjection, error) {
	project, err := s.ProjectRegistry.Get(ctx, view.scope.Project)
	if err != nil {
		return chatLocationProjection{}, workerWorkspaceProjection{}, err
	}
	project, err = s.Views.sourceViewProject(ctx, project, view)
	if err != nil {
		return chatLocationProjection{}, workerWorkspaceProjection{}, err
	}
	view.mu.Lock()
	includeWorkers := view.navigation.treeIntent.IncludeWorkers
	view.mu.Unlock()
	return s.readTreeChat(ctx, view.scope, project, chatID, includeWorkers)
}

// selectTreeChat shows chatID's places and workers, under the intent lock.
func (s *Trees) selectTreeChat(ctx context.Context, view *sourceView, chatID string, savedDisclosures []wire.SourceTreeDisclosure) error {
	locations, workers, err := s.readViewChat(ctx, view, chatID)
	if err != nil {
		return err
	}
	return view.installTreeChat(ctx, chatID, locations, workers, savedDisclosures)
}

// refreshTreeChat reads the shown chat's places again after something happened
// outside the project. Only a list that differs reaches the view. The disk is
// read without the intent lock, so a folder that does not answer delays no command.
func (s *Trees) refreshTreeChat(ctx context.Context, view *sourceView) {
	for {
		before := view.intentState()
		if before.chat == "" || view.ctx.Err() != nil {
			return
		}
		locations, workers, err := s.readViewChat(ctx, view, before.chat)
		if err != nil {
			return
		}
		view.intentMu.Lock()
		if !view.navigation.treeInitialized {
			view.navigation.chatRefreshDue = true
			view.intentMu.Unlock()
			return
		}
		if view.intentState() != before {
			view.intentMu.Unlock()
			continue
		}
		err = view.installTreeChat(ctx, before.chat, locations, workers, nil)
		changed := err == nil && view.intentState() != before
		view.intentMu.Unlock()
		if changed {
			s.sourceViewMoved(view)
		}
		return
	}
}

// installTreeChat replaces the appended outside roots and worker workspaces.
func (view *sourceView) installTreeChat(ctx context.Context, chatID string, locations chatLocationProjection, workers workerWorkspaceProjection, savedDisclosures []wire.SourceTreeDisclosure) error {
	view.mu.Lock()
	if workers.unread && view.navigation.treeIntent.ChatID == chatID {
		view.markWorkersUnreadLocked()
		view.mu.Unlock()
		return nil
	}
	chatChanged := view.navigation.treeIntent.ChatID != chatID
	outsideSame := reflect.DeepEqual(view.navigation.outside, locations.details)
	if !outsideSame {
		if _, err := view.navigation.tree.ReplaceOnDemandRoots(ctx, locations.roots); err != nil {
			view.mu.Unlock()
			return err
		}
		view.navigation.outside = locations.details
	}
	workersChanged, err := view.navigation.tree.ReplaceWorkerWorkspaces(ctx, chatID, workers.tree)
	if err != nil {
		view.mu.Unlock()
		return err
	}
	workersChanged = workersChanged || view.navigation.workersUnread != workers.unread || !workerDescriptorsEqual(view.navigation.workers, workers.details)
	view.navigation.workers = workers.details
	view.navigation.workerBranchRoots = workers.branchRoots
	view.navigation.workerFamilySessions = workers.familySessions
	view.navigation.workersUnread = workers.unread
	view.navigation.treeIntent.ChatID = chatID
	if chatChanged {
		view.navigation.pendingSavedDisclosures = append([]wire.SourceTreeDisclosure(nil), savedDisclosures...)
	}
	var toApply []wire.SourceTreeDisclosure
	if len(view.navigation.pendingSavedDisclosures) > 0 {
		known, pending, partErr := partitionChatDisclosures(nil, locations.roots, workers.tree, view.navigation.pendingSavedDisclosures)
		if partErr != nil {
			view.mu.Unlock()
			return partErr
		}
		toApply = known
		view.navigation.pendingSavedDisclosures = pending
	}
	if !outsideSame || workersChanged || len(toApply) > 0 {
		if view.navigation.treeIntent.Review != nil {
			view.changeTreeReview(view.navigation.treeIntent.Review)
		} else {
			view.projectionRevision = uuid.NewString()
			view.failure = nil
			if !view.reviewing.reviewPreparing {
				view.state = wire.SourceViewStateReady
			}
		}
	}
	view.mu.Unlock()
	if len(toApply) > 0 {
		return view.navigation.tree.DiscloseIfUnset(ctx, treeDisclosures(toApply)...)
	}
	return nil
}
