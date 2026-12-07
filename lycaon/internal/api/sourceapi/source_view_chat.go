package sourceapi

import (
	"context"
	"reflect"

	"github.com/google/uuid"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (view *sourceView) outsideLocations() []wire.SourceChatLocation {
	view.mu.Lock()
	defer view.mu.Unlock()
	return view.navigation.outside
}

// selectTreeChat replaces the appended roots under the current intent journal.
func (s *Trees) selectTreeChat(ctx context.Context, view *sourceView, chatID string) error {
	project, err := s.ProjectRegistry.Get(ctx, view.scope.Project)
	if err != nil {
		return err
	}
	project, err = s.Views.sourceViewProject(ctx, project, view)
	if err != nil {
		return err
	}
	locations, err := s.chatLocations(ctx, view.scope, project, chatID)
	if err != nil {
		return err
	}
	view.mu.Lock()
	defer view.mu.Unlock()
	if reflect.DeepEqual(view.navigation.outside, locations.details) {
		view.navigation.treeIntent.ChatID = chatID
		return nil
	}
	if _, err := view.navigation.tree.ReplaceOnDemandRoots(ctx, locations.roots); err != nil {
		return err
	}
	view.navigation.treeIntent.ChatID = chatID
	view.navigation.outside = locations.details
	if view.navigation.treeIntent.Review != nil {
		view.changeTreeReview(view.navigation.treeIntent.Review)
		return nil
	}
	view.projectionRevision = uuid.NewString()
	view.failure = nil
	if !view.reviewing.reviewPreparing {
		view.state = "ready"
	}
	return nil
}
