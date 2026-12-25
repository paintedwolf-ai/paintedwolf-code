package toolhost

import (
	"context"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// MutationServices owns reviewed file mutation tools.
type MutationServices struct {
	writeTool          *native.WriteTool
	restoreVersionTool *native.RestoreVersionTool
}

// SetContentReview holds every prepared change to the service's review rules.
// The tools that write text ask first, so that a person can take part of it.
func (r *Runtime) SetContentReview(service *ContentApplyService) {
	r.Executor.Boundary.SetContentReview(service.ReviewsFileChanges)
	if tool := r.Mutations.writeTool; tool != nil {
		tool.ContentApply = service
	}
	if tool := r.Mutations.restoreVersionTool; tool != nil {
		tool.ContentApply = service
	}
}

func (r *MutationServices) SetBlueprintWriteObserver(o native.BlueprintWriteObserver) func(context.Context) error {
	if r == nil {
		return func(context.Context) error { return nil }
	}
	return native.SetBlueprintWriteObserver(o)
}
