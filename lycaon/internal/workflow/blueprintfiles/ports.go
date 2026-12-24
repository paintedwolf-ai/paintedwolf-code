package blueprintfiles

import (
	"context"
	"github.com/lycaon/lycaon/pkg/api"
)

type Creator interface {
	CreateBlueprint(ctx context.Context, projectID, title, path, sourceWorkflowID string) (blueprintPath string, err error)
	ResolveDraft(ctx context.Context, projectID, blueprintPath string) error
	RetargetToTitle(ctx context.Context, projectID, path, title string) (string, error)
}

// Settler finishes an open move of a project's plan. Whoever uses the project's
// plan files calls it first, with their paths; no paths means any plan.
type Settler interface {
	Settle(ctx context.Context, projectID string, paths ...string) error
}

type Getter interface {
	Settler
	Get(ctx context.Context, projectID, path string) (*api.Blueprint, error)
}
