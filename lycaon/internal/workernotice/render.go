package workernotice

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Renderer renders worker execute failures from the user-notice catalog.
type Renderer struct {
	catalog *usernotice.Catalog
}

// NewRenderer wires catalog-backed worker failure copy.
func NewRenderer(catalog *usernotice.Catalog) *Renderer {
	return &Renderer{catalog: catalog}
}

// RenderExecuteFailure implements worker.ExecuteFailureRenderer.
func (r *Renderer) RenderExecuteFailure(err error) api.WorkerFailure {
	code := worker.ExecuteFailureCode(err)
	out := api.WorkerFailure{Code: code}
	if r == nil || r.catalog == nil {
		return out
	}
	var context map[string]any
	var capacityErr *adapter.WorkspaceCapacityError
	var claimRefusal *worker.ClaimRefusalError
	if errors.As(err, &capacityErr) {
		context = map[string]any{
			"reason": "capacity_preflight", "required": humanBytes(capacityErr.Required), "available": humanBytes(capacityErr.Available),
		}
	} else if errors.As(err, &claimRefusal) && claimRefusal.Refusal != "" {
		desc := workerstate.DescribeNextRefused(claimRefusal.Refusal, claimRefusal.Detail)
		context = map[string]any{
			"next_refused":        string(claimRefusal.Refusal),
			"next_refused_cause":  desc.Cause,
			"next_refused_action": desc.PersonAction,
		}
	}
	if missing, ok := errors.AsType[*workspace.MissingRepositoryError](err); ok {
		context = map[string]any{"reason": "missing_repository", "repository": missing.Repository, "folder": missing.Folder}
	}
	var borrowed *privategit.BorrowedObjectsError
	if errors.As(err, &borrowed) {
		context = map[string]any{"reason": "borrowed_objects", "folder": borrowed.Folder}
	}
	var unreadable *workspace.BranchUnreadableError
	if errors.As(err, &unreadable) {
		context = map[string]any{"reason": "unreadable", "folder": unreadable.Root}
	}
	if retained, ok := errors.AsType[*worker.UnsavedChangesError](err); ok {
		context = map[string]any{"reason": "unsaved", "place": string(retained.Files.Place), "folder": retained.Files.Folder, "continues": retained.Continues, "unlisted": retained.Inspection}
	}
	copy := r.catalog.RenderWire(code, context)
	out.Title = copy.Title
	out.Message = copy.Message
	out.SuggestedAction = copy.SuggestedAction
	for _, a := range copy.Actions {
		out.Actions = append(out.Actions, api.NoticeAction(a))
	}
	if placement, ok := r.catalog.Placement(code, nil); ok {
		out.Tier = api.NoticeTier(placement.Tier)
		out.Scope = api.NoticeScope(placement.Scope)
		out.Resolution = placement.ID
	}
	return out
}

func humanBytes(bytes uint64) string {
	const (
		gib = 1024 * 1024 * 1024
		mib = 1024 * 1024
	)
	if bytes >= gib {
		return fmt.Sprintf("%.1f GiB", float64(bytes)/gib)
	}
	if bytes >= mib {
		return fmt.Sprintf("%.1f MiB", float64(bytes)/mib)
	}
	return fmt.Sprintf("%d bytes", bytes)
}
