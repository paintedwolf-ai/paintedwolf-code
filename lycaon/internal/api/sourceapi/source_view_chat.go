package sourceapi

import (
	"context"
	"reflect"

	"github.com/lycaon/lycaon/internal/sourcetree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (view *sourceView) outsideLocations() []wire.SourceChatLocation {
	view.mu.Lock()
	defer view.mu.Unlock()
	return view.navigation.outside
}

// selectTreeChat replaces the appended outside roots and worker workspaces
// under the current intent journal (D28).
func (s *Trees) selectTreeChat(ctx context.Context, view *sourceView, chatID string) (*sourcetree.Filtered, error) {
	project, err := s.ProjectRegistry.Get(ctx, view.scope.Project)
	if err != nil {
		return nil, err
	}
	project, err = s.Views.sourceViewProject(ctx, project, view)
	if err != nil {
		return nil, err
	}
	locations, err := s.chatLocations(ctx, view.scope, project, chatID)
	if err != nil {
		return nil, err
	}
	view.mu.Lock()
	includeWorkers := view.navigation.treeIntent.IncludeWorkers
	view.mu.Unlock()
	workers, err := s.chatWorkerWorkspaces(ctx, view.scope, chatID, includeWorkers)
	if err != nil {
		return nil, err
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	outsideSame := reflect.DeepEqual(view.navigation.outside, locations.details)
	workersSame := workerDescriptorsEqual(view.navigation.workers, workers.details)
	wasUnavailable := view.navigation.workersUnavailable
	view.navigation.workerBranchRoots = workers.branchRoots
	view.navigation.workerFamilySessions = workers.familySessions
	view.navigation.workersUnavailable = false
	if outsideSame && workersSame && !wasUnavailable {
		view.navigation.treeIntent.ChatID = chatID
		return nil, nil
	}
	if !outsideSame {
		if _, err := view.navigation.tree.ReplaceOnDemandRoots(ctx, locations.roots); err != nil {
			return nil, err
		}
		view.navigation.outside = locations.details
	}
	if !workersSame {
		if _, err := view.navigation.tree.ReplaceWorkerWorkspaces(ctx, workers.tree); err != nil {
			return nil, err
		}
		view.navigation.workers = workers.details
	}
	view.navigation.treeIntent.ChatID = chatID
	if view.navigation.treeIntent.Review != nil {
		return view.changeTreeReview(view.navigation.treeIntent.Review), nil
	}
	return view.changeTreeFilter(view.navigation.treeIntent.Filter), nil
}
