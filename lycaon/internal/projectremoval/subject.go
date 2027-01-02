package projectremoval

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Removal is one accepted attempt on a whole project, or on one of its folders.
type Removal struct {
	ProjectID string
	// RootID names the folder; empty deletes the project.
	RootID           string
	Force            bool
	DependentsDigest string
	// Gate settles whether a cancel or the removal wins.
	Gate *CancelGate
	// Drained waits for the turns that the project had already admitted.
	Drained func(context.Context) error
	// Released runs work once the project admits turns again.
	Released func(func())
	// Progress reports how far the removal has come.
	Progress func(wire.ProjectRemovalProgress)
	// LeavesChanged adds files that interrupted merges leave changed to the record.
	// Call it before their changes are closed: from then on only the record names them.
	LeavesChanged func(files []string) error
	// Owes records the follow-up. Call it before the folder or project goes.
	Owes func(FollowUp) error
}

// reviewRoot refuses a folder removal that could never succeed.
func (o *Owner) reviewRoot(ctx context.Context, projectID string, req wire.ProjectRemovalRequest) error {
	p, err := project.GetForRemoval(ctx, o.Projects, projectID)
	if err != nil {
		return err
	}
	if len(req.RemoveExtensions) > 0 {
		return ErrInvalidSelection
	}
	if p.IsDraft {
		return project.ErrDraftRootImmutable
	}
	if !hasRoot(p, req.RootID) {
		return project.ErrRootNotFound
	}
	return nil
}

// observe records what the registry holds of the project and the folder.
func (o *Owner) observe(ctx context.Context, result *wire.ProjectRemovalResult) error {
	p, err := project.GetForRemoval(ctx, o.Projects, result.ProjectID)
	gone := errors.Is(err, project.ErrNotFound)
	if err != nil && !gone {
		return err
	}
	result.ProjectState = "retained"
	if gone {
		result.ProjectState = "deleted"
	}
	if result.RootID != "" {
		result.RootState = "removed"
		if !gone && hasRoot(p, result.RootID) {
			result.RootState = "retained"
		}
	}
	return nil
}

// removed reports whether the subject of the operation is gone.
func removed(result wire.ProjectRemovalResult) bool {
	if result.RootID != "" {
		return result.RootState == "removed"
	}
	return result.ProjectState == "deleted"
}

func hasRoot(p *project.Project, rootID string) bool {
	return slices.ContainsFunc(p.Roots, func(root project.Root) bool { return root.ID == rootID })
}

// outcomeReasons tells a person what became of the subject.
type outcomeReasons struct {
	removed, retained, unknown, stoppedRemoved, stoppedRetained string
	// partial and stoppedPartial apply after the point of no return.
	partial, stoppedPartial string
}

func reasonsFor(folder bool) outcomeReasons {
	if folder {
		return outcomeReasons{
			removed:         "The folder is no longer part of the project.",
			retained:        "The folder could not be removed from the project.",
			unknown:         "The app could not confirm whether the folder was removed.",
			stoppedRemoved:  "The folder was removed, but the app stopped before the removal had finished.",
			stoppedRetained: "The app stopped during the removal. The folder is still part of the project.",
			partial:         "The folder could not be removed from the project.",
			stoppedPartial:  "The app stopped during the removal. The folder is still part of the project.",
		}
	}
	const interrupted = "Removal was interrupted. Review the project and extension settings before starting another operation."
	return outcomeReasons{
		removed:         "The project is no longer registered. Extensions were kept because this removal did not complete.",
		retained:        "The project could not be deleted. Extensions were kept.",
		unknown:         "The project removal outcome could not be confirmed. Extensions were kept.",
		stoppedRemoved:  interrupted,
		stoppedRetained: interrupted,
		partial:         "Some or all chats are already deleted, but the project itself is still there. Delete the project again to finish.",
		stoppedPartial:  "Deletion was interrupted after it started. Some or all chats are already deleted, but the project itself is still there. Delete the project again to finish.",
	}
}
