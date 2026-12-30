package projectadmin

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// tell writes in one chat what the removal of a folder did.
func (s *Removal) tell(ctx context.Context, result wire.ProjectRemovalResult, owed projectremoval.FollowUp, chat projectremoval.ChatNotice) error {
	return s.Sessions.ProjectControl.TellChatOfRemovedFolder(ctx, result.ProjectID, result.OperationID, owed, chat)
}

// cleanUp removes what the app kept of the folders. One step that fails keeps
// none of the others from its turn.
func (s *Removal) cleanUp(ctx context.Context, result wire.ProjectRemovalResult, paths []string) error {
	var errs []error
	// No chat can rewind into a folder that its project no longer has.
	for _, path := range paths {
		if err := s.Roots.removeRootCheckpoints(ctx, result.ProjectID, path); err != nil {
			errs = append(errs, fmt.Errorf("remove checkpoints of %s: %w", path, err))
		}
	}
	if result.RootID == "" {
		// Project deletion removes only engine-managed storage.
		if err := project.RemoveDraftScratch(s.DataDir, result.ProjectID); err != nil {
			errs = append(errs, fmt.Errorf("remove draft scratch: %w", err))
		}
	}
	return errors.Join(errs...)
}
