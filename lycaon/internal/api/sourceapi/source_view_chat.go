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
// project and its workers, each with its own scratch.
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

// selectTreeChat replaces the appended outside roots and worker workspaces
// under the current intent journal.
func (s *Trees) selectTreeChat(ctx context.Context, view *sourceView, chatID string) error {
	project, err := s.ProjectRegistry.Get(ctx, view.scope.Project)
	if err != nil {
		return err
	}
	project, err = s.Views.sourceViewProject(ctx, project, view)
	if err != nil {
		return err
	}
	view.mu.Lock()
	includeWorkers := view.navigation.treeIntent.IncludeWorkers
	view.mu.Unlock()
	locations, workers, err := s.readTreeChat(ctx, view.scope, project, chatID, includeWorkers)
	if err != nil {
		return err
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	outsideSame := reflect.DeepEqual(view.navigation.outside, locations.details)
	if !outsideSame {
		if _, err := view.navigation.tree.ReplaceOnDemandRoots(ctx, locations.roots); err != nil {
			return err
		}
		view.navigation.outside = locations.details
	}
	workersChanged, err := view.navigation.tree.ReplaceWorkerWorkspaces(ctx, chatID, workers.tree)
	if err != nil {
		return err
	}
	wasUnavailable := view.navigation.workersUnavailable
	view.navigation.workers = workers.details
	view.navigation.workerBranchRoots = workers.branchRoots
	view.navigation.workerFamilySessions = workers.familySessions
	view.navigation.workersUnavailable = false
	view.navigation.treeIntent.ChatID = chatID
	if outsideSame && !workersChanged && !wasUnavailable {
		return nil
	}
	if view.navigation.treeIntent.Review != nil {
		view.changeTreeReview(view.navigation.treeIntent.Review)
		return nil
	}
	view.projectionRevision = uuid.NewString()
	view.failure = nil
	if !view.reviewing.reviewPreparing {
		view.state = wire.SourceViewStateReady
	}
	return nil
}
