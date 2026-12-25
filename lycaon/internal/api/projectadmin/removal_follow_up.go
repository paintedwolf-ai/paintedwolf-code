package projectadmin

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// followUp does what a finished removal owes. Every step can be repeated, and
// one that fails keeps none of the others from its turn.
func (s *Removal) followUp(ctx context.Context, result wire.ProjectRemovalResult, owed projectremoval.FollowUp) error {
	errs := []error{s.Sessions.ProjectControl.TellChatsOfRemovedFolder(ctx, result.OperationID, owed.Label, owed.Chats)}
	// No chat can rewind into a folder that its project no longer has.
	for _, path := range owed.Paths {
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
